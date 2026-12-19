use std::{
    collections::BTreeSet,
    fmt, fs, io,
    path::{Component, Path, PathBuf},
    sync::{Arc, Mutex},
};
use walkdir::WalkDir;

type CapacityProbe = dyn Fn(&Path) -> io::Result<u64> + Send + Sync;

#[derive(Clone)]
pub struct WorkspaceBudget {
    inner: Arc<BudgetInner>,
}

struct BudgetInner {
    root: PathBuf,
    max_bytes: u64,
    state: Mutex<BudgetState>,
    capacity_probe: Arc<CapacityProbe>,
}

#[derive(Default)]
struct BudgetState {
    baseline_bytes: Option<u64>,
    pending_growth: u64,
    pending_temp_bytes: u64,
    destinations: BTreeSet<PathBuf>,
}

pub struct ReplaceReservation {
    inner: Arc<BudgetInner>,
    destination: PathBuf,
    old_len: u64,
    new_len: u64,
    growth: u64,
    reserved_temp: u64,
    active: bool,
}

pub type Reservation = ReplaceReservation;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct WorkspaceBudgetError {
    kind: WorkspaceBudgetErrorKind,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum WorkspaceBudgetErrorKind {
    InvalidLimit,
    InvalidPath,
    DestinationBusy,
    Inspect,
    LogicalCapacity,
    FilesystemCapacity,
}

impl WorkspaceBudget {
    pub fn new(root: impl AsRef<Path>, max_bytes: u64) -> Result<Self, WorkspaceBudgetError> {
        Self::with_capacity_probe(root, max_bytes, Arc::new(available_space))
    }

    pub fn with_capacity_probe(
        root: impl AsRef<Path>,
        max_bytes: u64,
        capacity_probe: Arc<CapacityProbe>,
    ) -> Result<Self, WorkspaceBudgetError> {
        if max_bytes == 0 {
            return Err(WorkspaceBudgetError::new(
                WorkspaceBudgetErrorKind::InvalidLimit,
            ));
        }
        let root = if root.as_ref().is_absolute() {
            root.as_ref().to_path_buf()
        } else {
            std::env::current_dir()
                .map_err(|_| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect))?
                .join(root)
        };
        fs::create_dir_all(&root)
            .map_err(|_| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect))?;
        if fs::symlink_metadata(&root)
            .map_err(|_| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect))?
            .file_type()
            .is_symlink()
        {
            return Err(WorkspaceBudgetError::new(
                WorkspaceBudgetErrorKind::InvalidPath,
            ));
        }
        Ok(Self {
            inner: Arc::new(BudgetInner {
                root,
                max_bytes,
                state: Mutex::new(BudgetState::default()),
                capacity_probe,
            }),
        })
    }

    pub fn begin_replace(
        &self,
        path: impl AsRef<Path>,
    ) -> Result<ReplaceReservation, WorkspaceBudgetError> {
        let destination = self.checked_path(path.as_ref())?;
        let mut state = self
            .inner
            .state
            .lock()
            .map_err(|_| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect))?;
        if state.destinations.contains(&destination) {
            return Err(WorkspaceBudgetError::new(
                WorkspaceBudgetErrorKind::DestinationBusy,
            ));
        }
        let old_len = existing_file_len(&destination)?;
        let target_namespace = destination
            .strip_prefix(&self.inner.root)
            .ok()
            .and_then(|rel| rel.components().next())
            .and_then(|component| match component {
                Component::Normal(name) => Some(self.inner.root.join(name)),
                _ => None,
            });
        if state.destinations.is_empty() {
            state.baseline_bytes = Some(workspace_size(
                &self.inner.root,
                target_namespace.as_deref(),
            )?);
        }
        state.destinations.insert(destination.clone());
        Ok(ReplaceReservation {
            inner: Arc::clone(&self.inner),
            destination,
            old_len,
            new_len: old_len,
            growth: 0,
            reserved_temp: 0,
            active: true,
        })
    }

    pub fn reserve_replace(
        &self,
        path: impl AsRef<Path>,
        new_len: u64,
    ) -> Result<ReplaceReservation, WorkspaceBudgetError> {
        let mut reservation = self.begin_replace(path)?;
        reservation.reserve_total(new_len)?;
        Ok(reservation)
    }

    pub fn root(&self) -> &Path {
        &self.inner.root
    }

    pub fn max_bytes(&self) -> u64 {
        self.inner.max_bytes
    }

    fn checked_path(&self, path: &Path) -> Result<PathBuf, WorkspaceBudgetError> {
        if path
            .components()
            .any(|component| matches!(component, Component::ParentDir))
        {
            return Err(WorkspaceBudgetError::new(
                WorkspaceBudgetErrorKind::InvalidPath,
            ));
        }
        let path = if path.is_absolute() {
            path.to_path_buf()
        } else {
            self.inner.root.join(path)
        };
        if path == self.inner.root || !path.starts_with(&self.inner.root) {
            return Err(WorkspaceBudgetError::new(
                WorkspaceBudgetErrorKind::InvalidPath,
            ));
        }
        let relative = path
            .strip_prefix(&self.inner.root)
            .map_err(|_| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::InvalidPath))?;
        let mut current = self.inner.root.clone();
        for component in relative.components() {
            let Component::Normal(name) = component else {
                continue;
            };
            current.push(name);
            match fs::symlink_metadata(&current) {
                Ok(metadata) if metadata.file_type().is_symlink() => {
                    return Err(WorkspaceBudgetError::new(
                        WorkspaceBudgetErrorKind::InvalidPath,
                    ));
                }
                Ok(_) => {}
                Err(error) if error.kind() == io::ErrorKind::NotFound => break,
                Err(_) => {
                    return Err(WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect));
                }
            }
        }
        Ok(path)
    }
}

impl ReplaceReservation {
    pub fn reserve_total(&mut self, new_len: u64) -> Result<(), WorkspaceBudgetError> {
        if !self.active {
            return Err(WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect));
        }
        let wanted_growth = new_len.saturating_sub(self.old_len);
        let additional_growth = wanted_growth.saturating_sub(self.growth);
        let additional_temp = new_len.saturating_sub(self.reserved_temp);
        if additional_growth == 0 && additional_temp == 0 {
            self.new_len = new_len;
            return Ok(());
        }
        let mut state = self
            .inner
            .state
            .lock()
            .map_err(|_| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect))?;
        let baseline = state
            .baseline_bytes
            .ok_or_else(|| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect))?;
        let next_pending_growth = state
            .pending_growth
            .checked_add(additional_growth)
            .ok_or_else(|| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::LogicalCapacity))?;
        if additional_growth > 0 {
            let reserved_total = baseline.checked_add(next_pending_growth).ok_or_else(|| {
                WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::LogicalCapacity)
            })?;
            if reserved_total > self.inner.max_bytes {
                return Err(WorkspaceBudgetError::new(
                    WorkspaceBudgetErrorKind::LogicalCapacity,
                ));
            }
        }
        let next_pending_temp = state
            .pending_temp_bytes
            .checked_add(additional_temp)
            .ok_or_else(|| {
                WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::FilesystemCapacity)
            })?;
        if additional_temp > 0 {
            let available = (self.inner.capacity_probe)(&self.inner.root)
                .map_err(|_| WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect))?;
            if next_pending_temp > available {
                return Err(WorkspaceBudgetError::new(
                    WorkspaceBudgetErrorKind::FilesystemCapacity,
                ));
            }
        }
        state.pending_growth = next_pending_growth;
        state.pending_temp_bytes = next_pending_temp;
        self.growth = self.growth.saturating_add(additional_growth);
        self.reserved_temp = self.reserved_temp.saturating_add(additional_temp);
        self.new_len = new_len;
        Ok(())
    }

    pub fn commit(mut self) {
        self.release(true);
    }

    pub fn destination(&self) -> &Path {
        &self.destination
    }

    fn release(&mut self, committed: bool) {
        if !self.active {
            return;
        }
        if let Ok(mut state) = self.inner.state.lock() {
            if committed && let Some(baseline) = state.baseline_bytes.as_mut() {
                *baseline = baseline
                    .saturating_sub(self.old_len)
                    .saturating_add(self.new_len);
            }
            state.pending_growth = state.pending_growth.saturating_sub(self.growth);
            state.pending_temp_bytes = state.pending_temp_bytes.saturating_sub(self.reserved_temp);
            state.destinations.remove(&self.destination);
            if state.destinations.is_empty() {
                state.baseline_bytes = None;
            }
        }
        self.active = false;
    }
}

impl Drop for ReplaceReservation {
    fn drop(&mut self) {
        self.release(false);
    }
}

impl fmt::Debug for ReplaceReservation {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("ReplaceReservation")
            .field("destination", &self.destination)
            .field("old_len", &self.old_len)
            .field("new_len", &self.new_len)
            .field("growth", &self.growth)
            .field("active", &self.active)
            .finish()
    }
}

impl fmt::Debug for WorkspaceBudget {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("WorkspaceBudget")
            .field("root", &self.inner.root)
            .field("max_bytes", &self.inner.max_bytes)
            .finish()
    }
}

impl WorkspaceBudgetError {
    fn new(kind: WorkspaceBudgetErrorKind) -> Self {
        Self { kind }
    }

    pub fn is_invalid_path(&self) -> bool {
        self.kind == WorkspaceBudgetErrorKind::InvalidPath
    }
}

impl fmt::Display for WorkspaceBudgetError {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str(match self.kind {
            WorkspaceBudgetErrorKind::InvalidLimit => {
                "workspace capacity limit must be greater than zero"
            }
            WorkspaceBudgetErrorKind::InvalidPath => "workspace budget path is outside its root",
            WorkspaceBudgetErrorKind::DestinationBusy => {
                "workspace destination already has an active replacement"
            }
            WorkspaceBudgetErrorKind::Inspect => "workspace capacity could not be inspected",
            WorkspaceBudgetErrorKind::LogicalCapacity => "workspace capacity limit exceeded",
            WorkspaceBudgetErrorKind::FilesystemCapacity => {
                "underlying filesystem capacity is insufficient"
            }
        })
    }
}

impl std::error::Error for WorkspaceBudgetError {}

#[cfg(unix)]
#[allow(clippy::unnecessary_cast)]
fn available_space(path: &Path) -> io::Result<u64> {
    let stat = rustix::fs::statvfs(path).map_err(io::Error::from)?;
    let unit = if stat.f_frsize > 0 {
        stat.f_frsize as u64
    } else {
        stat.f_bsize as u64
    };
    Ok((stat.f_bavail as u64).saturating_mul(unit))
}

#[cfg(not(unix))]
fn available_space(_path: &Path) -> io::Result<u64> {
    Err(io::Error::new(
        io::ErrorKind::Unsupported,
        "available_space requires Unix",
    ))
}

fn workspace_size(
    root: &Path,
    target_namespace_root: Option<&Path>,
) -> Result<u64, WorkspaceBudgetError> {
    let mut total = 0_u64;
    let walker = WalkDir::new(root)
        .follow_links(false)
        .into_iter()
        .filter_entry(|entry| !(entry.depth() == 1 && entry.file_name() == ".runtime-jails"));
    for entry in walker {
        let entry = match entry {
            Ok(entry) => entry,
            Err(error) if is_tolerable_walk_error(&error, target_namespace_root) => continue,
            Err(_) => return Err(WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect)),
        };
        if entry.file_type().is_file() {
            let metadata = match entry.metadata() {
                Ok(metadata) => metadata,
                Err(error) if is_tolerable_walk_error(&error, target_namespace_root) => continue,
                Err(_) => {
                    return Err(WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect));
                }
            };
            total = total.checked_add(metadata.len()).ok_or_else(|| {
                WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::LogicalCapacity)
            })?;
        }
    }
    Ok(total)
}

fn is_tolerable_walk_error(error: &walkdir::Error, target_namespace_root: Option<&Path>) -> bool {
    if error.depth() == 0 {
        return false;
    }
    let Some(io_error) = error.io_error() else {
        return false;
    };
    match io_error.kind() {
        io::ErrorKind::NotFound => true,
        io::ErrorKind::PermissionDenied => match (target_namespace_root, error.path()) {
            (Some(ns_root), Some(err_path)) => !err_path.starts_with(ns_root),
            (Some(_), None) => false,
            (None, _) => true,
        },
        _ => false,
    }
}

fn existing_file_len(path: &Path) -> Result<u64, WorkspaceBudgetError> {
    match fs::symlink_metadata(path) {
        Ok(metadata) if metadata.file_type().is_file() => Ok(metadata.len()),
        Ok(_) => Err(WorkspaceBudgetError::new(
            WorkspaceBudgetErrorKind::InvalidPath,
        )),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(0),
        Err(_) => Err(WorkspaceBudgetError::new(WorkspaceBudgetErrorKind::Inspect)),
    }
}
