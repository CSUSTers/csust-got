package agentv3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"csust-got/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	alphaSkillContent = "# Alpha\nAlpha skill.\n"
	alphaContentSHA   = "1fbaf47fc271ddf43f40756a9a3d2776156e7e2c6472bf9bf4cd66ea143be574"
)

func TestLoadAgentV3FilesystemSkillSnapshotDirectChildrenAndLimits(t *testing.T) {
	root := t.TempDir()
	writeSkillTestFile(t, filepath.Join(root, "README.md"), "ignored root file")
	writeSkillTestFile(t, filepath.Join(root, "alpha", "SKILL.md"), alphaSkillContent)
	writeSkillTestFile(t, filepath.Join(root, "alpha", "scripts", "tool.sh"), "#!/bin/sh\n")
	writeSkillTestFile(t, filepath.Join(root, "alpha", "nested", "ignored", "SKILL.md"), "not discovered")

	snapshot, err := loadAgentV3FilesystemSkillSnapshot(root, agentV3SkillSourceRuntimeGlobal)
	if err != nil {
		t.Fatalf("load direct children: %v", err)
	}
	if snapshot.SchemaVersion != agentV3SkillSchemaVersion {
		t.Fatalf("schema version = %d, want %d", snapshot.SchemaVersion, agentV3SkillSchemaVersion)
	}
	if len(snapshot.Skills) != 1 {
		t.Fatalf("skill count = %d, want 1", len(snapshot.Skills))
	}
	got := snapshot.Skills[0]
	if got.Name != "alpha" || got.Description != "Alpha skill." || got.Content != alphaSkillContent || got.SHA256 != alphaContentSHA || got.Source != agentV3SkillSourceRuntimeGlobal || got.VirtualPath != "/skills/alpha/SKILL.md" {
		t.Fatalf("unexpected descriptor: %#v", got)
	}

	t.Run("64 KiB accepted and 64 KiB plus one rejected", func(t *testing.T) {
		acceptedRoot := t.TempDir()
		writeSkillTestFile(t, filepath.Join(acceptedRoot, "accepted", "SKILL.md"), skillContentOfBytes(agentV3SkillFileMaxBytes))
		if _, err := loadAgentV3FilesystemSkillSnapshot(acceptedRoot, agentV3SkillSourceBotLocal); err != nil {
			t.Fatalf("load 64 KiB skill: %v", err)
		}

		rejectedRoot := t.TempDir()
		writeSkillTestFile(t, filepath.Join(rejectedRoot, "rejected", "SKILL.md"), skillContentOfBytes(agentV3SkillFileMaxBytes+1))
		if _, err := loadAgentV3FilesystemSkillSnapshot(rejectedRoot, agentV3SkillSourceBotLocal); err == nil {
			t.Fatal("64 KiB plus one skill was accepted")
		}
	})

	t.Run("128 skills accepted and 129 rejected", func(t *testing.T) {
		acceptedRoot := t.TempDir()
		writeSkillFixtures(t, acceptedRoot, agentV3SkillsMaxCount, 32)
		accepted, err := loadAgentV3FilesystemSkillSnapshot(acceptedRoot, agentV3SkillSourceBotLocal)
		if err != nil {
			t.Fatalf("load 128 skills: %v", err)
		}
		if len(accepted.Skills) != agentV3SkillsMaxCount {
			t.Fatalf("accepted count = %d, want %d", len(accepted.Skills), agentV3SkillsMaxCount)
		}

		rejectedRoot := t.TempDir()
		writeSkillFixtures(t, rejectedRoot, agentV3SkillsMaxCount+1, 32)
		if _, err := loadAgentV3FilesystemSkillSnapshot(rejectedRoot, agentV3SkillSourceBotLocal); err == nil {
			t.Fatal("129 skills were accepted")
		}
	})

	t.Run("one MiB aggregate accepted and overflow rejected", func(t *testing.T) {
		acceptedRoot := t.TempDir()
		writeSkillFixtures(t, acceptedRoot, agentV3SkillsMaxContentBytes/agentV3SkillFileMaxBytes, agentV3SkillFileMaxBytes)
		if _, err := loadAgentV3FilesystemSkillSnapshot(acceptedRoot, agentV3SkillSourceBotLocal); err != nil {
			t.Fatalf("load one MiB aggregate: %v", err)
		}

		rejectedRoot := t.TempDir()
		writeSkillFixtures(t, rejectedRoot, agentV3SkillsMaxContentBytes/agentV3SkillFileMaxBytes, agentV3SkillFileMaxBytes)
		writeSkillTestFile(t, filepath.Join(rejectedRoot, "overflow", "SKILL.md"), "Description\n")
		if _, err := loadAgentV3FilesystemSkillSnapshot(rejectedRoot, agentV3SkillSourceBotLocal); err == nil {
			t.Fatal("aggregate content over one MiB was accepted")
		}
	})
}

func TestLoadAgentV3FilesystemSkillSnapshotRejectsSymlinksAndMalformedEntries(t *testing.T) {
	t.Run("root symlink lexical forms", func(t *testing.T) {
		parent := t.TempDir()
		target := filepath.Join(parent, "target")
		writeSkillTestFile(t, filepath.Join(target, "alpha", "SKILL.md"), alphaSkillContent)
		link := filepath.Join(parent, "root-link")
		createSkillTestSymlink(t, target, link)

		for _, test := range []struct {
			name string
			root string
		}{
			{name: "raw", root: link},
			{name: "trailing separator", root: link + string(filepath.Separator)},
			{name: "terminal dot", root: link + string(filepath.Separator) + "."},
		} {
			t.Run(test.name, func(t *testing.T) {
				if _, err := loadAgentV3FilesystemSkillSnapshot(test.root, agentV3SkillSourceBotLocal); err == nil {
					t.Fatal("root symlink was accepted")
				}
			})
		}
	})

	t.Run("direct child symlink", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "target")
		writeSkillTestFile(t, filepath.Join(target, "SKILL.md"), alphaSkillContent)
		createSkillTestSymlink(t, target, filepath.Join(root, "alpha"))
		if _, err := loadAgentV3FilesystemSkillSnapshot(root, agentV3SkillSourceBotLocal); err == nil {
			t.Fatal("direct child symlink was accepted")
		}
	})

	t.Run("SKILL.md symlink", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(root, "target.md")
		writeSkillTestFile(t, target, alphaSkillContent)
		link := filepath.Join(root, "alpha", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatalf("make skill directory: %v", err)
		}
		createSkillTestSymlink(t, target, link)
		if _, err := loadAgentV3FilesystemSkillSnapshot(root, agentV3SkillSourceBotLocal); err == nil {
			t.Fatal("SKILL.md symlink was accepted")
		}
	})

	for _, test := range []struct {
		name  string
		setup func(root string)
	}{
		{
			name: "noncanonical direct directory",
			setup: func(root string) {
				writeSkillTestFile(t, filepath.Join(root, "Alpha_Name", "SKILL.md"), alphaSkillContent)
			},
		},
		{
			name: "missing SKILL.md",
			setup: func(root string) {
				if err := os.Mkdir(filepath.Join(root, "alpha"), 0o755); err != nil {
					t.Fatalf("make skill directory: %v", err)
				}
			},
		},
		{
			name: "nonregular SKILL.md",
			setup: func(root string) {
				if err := os.MkdirAll(filepath.Join(root, "alpha", "SKILL.md"), 0o755); err != nil {
					t.Fatalf("make nonregular SKILL.md: %v", err)
				}
			},
		},
		{
			name: "invalid UTF-8",
			setup: func(root string) {
				writeSkillTestBytes(t, filepath.Join(root, "alpha", "SKILL.md"), []byte("# Heading\n\xff\n"))
			},
		},
		{
			name: "empty content",
			setup: func(root string) {
				writeSkillTestFile(t, filepath.Join(root, "alpha", "SKILL.md"), "")
			},
		},
		{
			name: "no prose description",
			setup: func(root string) {
				writeSkillTestFile(t, filepath.Join(root, "alpha", "SKILL.md"), "# Heading\n## Still a heading\n")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			test.setup(root)
			if _, err := loadAgentV3FilesystemSkillSnapshot(root, agentV3SkillSourceBotLocal); err == nil {
				t.Fatal("malformed skill entry was accepted")
			}
		})
	}
}

func TestValidateAgentV3FilesystemSkillRootPath(t *testing.T) {
	separator := string(filepath.Separator)
	for _, test := range []struct {
		name  string
		root  string
		valid bool
	}{
		{name: "canonical relative", root: "skills", valid: true},
		{name: "canonical temporary absolute", root: t.TempDir(), valid: true},
		{name: "filesystem root", root: separator, valid: true},
		{name: "empty", root: ""},
		{name: "trailing separator", root: "skills" + separator},
		{name: "terminal current directory", root: "skills" + separator + "."},
		{name: "terminal parent directory", root: "skills" + separator + ".."},
		{name: "duplicate separator", root: "skills" + separator + separator + "nested"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateAgentV3FilesystemSkillRootPath(test.root)
			if (err == nil) != test.valid {
				t.Fatalf("validate root %q error = %v, want valid=%t", test.root, err, test.valid)
			}
		})
	}
}

func TestLoadAgentV3FilesystemSkillSnapshotRejectsSwapRace(t *testing.T) {
	root := t.TempDir()
	attacker := filepath.Join(root, "alpha", "attacker.md")
	writeSkillTestFile(t, filepath.Join(root, "alpha", "SKILL.md"), alphaSkillContent)
	writeSkillTestFile(t, attacker, "# Attacker\nAttacker content.\n")

	snapshot, err := loadAgentV3FilesystemSkillSnapshotWithHooks(root, agentV3SkillSourceBotLocal, &agentV3FilesystemSkillLoadHooks{
		afterSkillCheck: func(string) { swapSkillTestPathWithSymlink(t, filepath.Join(root, "alpha", "SKILL.md"), attacker) },
	})
	assertSkillTestSwapRejected(t, snapshot, err, "Attacker content.")
}

func TestParseAgentV3CanonicalSkillNameNormalizesThenValidates(t *testing.T) {
	for _, test := range []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: " Alpha_Name ", want: "alpha-name"},
		{raw: "a--b", want: "a--b"},
		{raw: "", wantErr: true},
		{raw: "-alpha", wantErr: true},
		{raw: "alpha!", wantErr: true},
		{raw: "alpha name", wantErr: true},
		{raw: strings.Repeat("a", 65), wantErr: true},
		{raw: "技能", wantErr: true},
	} {
		t.Run(strconv.Quote(test.raw), func(t *testing.T) {
			got, err := parseAgentV3CanonicalSkillName(test.raw)
			if test.wantErr {
				if err == nil {
					t.Fatalf("parse(%q) = %q, nil error", test.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse(%q): %v", test.raw, err)
			}
			if got != test.want {
				t.Fatalf("parse(%q) = %q, want %q", test.raw, got, test.want)
			}
		})
	}
}

func TestAgentV3SkillDescriptionUsesFirstProseLineAndRuneLimit(t *testing.T) {
	for _, test := range []struct {
		name    string
		content string
		want    string
		wantErr bool
	}{
		{name: "skips headings and blank lines", content: "\n# Heading\n### More heading\n  First prose line  \nSecond line\n", want: "First prose line"},
		{name: "hash without whitespace is prose", content: "#not-heading\n", want: "#not-heading"},
		{name: "unicode whitespace after heading marker", content: "#\u00a0Heading\nDescription\n", want: "Description"},
		{name: "rune limit", content: "# Heading\n" + strings.Repeat("界", 201), want: strings.Repeat("界", 200)},
		{name: "empty", content: "", wantErr: true},
		{name: "whitespace only", content: " \n\t\n", wantErr: true},
		{name: "headings only", content: "# Heading\n###### Last\n", wantErr: true},
		{name: "invalid UTF-8", content: string([]byte{'\xff'}), wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			descriptor := agentV3SkillDescriptor{
				Name:        "alpha",
				Description: test.want,
				Content:     test.content,
				VirtualPath: "/skills/alpha/SKILL.md",
			}
			snapshot, err := newAgentV3SkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{descriptor})
			if test.wantErr {
				if err == nil {
					t.Fatal("invalid description input was accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("make snapshot: %v", err)
			}
			if len(snapshot.Skills) != 1 || snapshot.Skills[0].Description != test.want {
				t.Fatalf("description = %#v, want %q", snapshot.Skills, test.want)
			}
			if utf8.RuneCountInString(snapshot.Skills[0].Description) > 200 {
				t.Fatalf("description is longer than 200 runes: %q", snapshot.Skills[0].Description)
			}
		})
	}
}

func TestValidateAgentV3SkillSnapshotRejectsSameSourceDuplicatesAndHashMismatch(t *testing.T) {
	valid := testSkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{
		{Name: "alpha", Description: "Alpha skill.", Content: alphaSkillContent, VirtualPath: "/skills/alpha/SKILL.md"},
		{Name: "beta", Description: "Beta skill.", Content: "# Beta\nBeta skill.\n", VirtualPath: "/skills/beta/SKILL.md"},
	})
	if _, err := validateAgentV3SkillSnapshot(valid, agentV3SkillSourceBotLocal); err != nil {
		t.Fatalf("validate valid snapshot: %v", err)
	}

	duplicate := testSkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{
		{Name: "alpha", Description: "Alpha skill.", Content: alphaSkillContent, VirtualPath: "/skills/alpha/SKILL.md"},
		{Name: "alpha", Description: "Another alpha.", Content: "# Alpha\nAnother alpha.\n", VirtualPath: "/skills/alpha/SKILL.md"},
	})
	if _, err := validateAgentV3SkillSnapshot(duplicate, agentV3SkillSourceBotLocal); err == nil {
		t.Fatal("same-source duplicate names were accepted")
	}

	contentHashMismatch := valid
	contentHashMismatch.Skills = append([]agentV3SkillDescriptor(nil), valid.Skills...)
	contentHashMismatch.Skills[0].SHA256 = strings.Repeat("0", 64)
	contentHashMismatch.SnapshotSHA256 = testSkillSnapshotSHA(contentHashMismatch.SchemaVersion, contentHashMismatch.Skills)
	if _, err := validateAgentV3SkillSnapshot(contentHashMismatch, agentV3SkillSourceBotLocal); err == nil {
		t.Fatal("content hash mismatch was accepted")
	}

	snapshotHashMismatch := valid
	snapshotHashMismatch.SnapshotSHA256 = strings.Repeat("0", 64)
	if _, err := validateAgentV3SkillSnapshot(snapshotHashMismatch, agentV3SkillSourceBotLocal); err == nil {
		t.Fatal("snapshot hash mismatch was accepted")
	}
}

func TestMergeAgentV3SkillSnapshotsAppliesPrecedenceAndStableSort(t *testing.T) {
	runtimeGlobal := testSkillSnapshot(agentV3SkillSourceRuntimeGlobal, []agentV3SkillDescriptor{
		{Name: "alpha", Description: "Runtime alpha.", Content: "# Alpha\nRuntime alpha.\n", VirtualPath: "/skills/alpha/SKILL.md"},
		{Name: "beta", Description: "Runtime beta.", Content: "# Beta\nRuntime beta.\n", VirtualPath: "/skills/beta/SKILL.md"},
	})
	botLocal := testSkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{
		{Name: "alpha", Description: "Bot alpha.", Content: "# Alpha\nBot alpha.\n", VirtualPath: "/skills/alpha/SKILL.md"},
	})
	builtin := testSkillSnapshot(agentV3SkillSourceBuiltin, []agentV3SkillDescriptor{
		{Name: "alpha", Description: "Builtin alpha.", Content: "Builtin alpha.", VirtualPath: ""},
		{Name: "gamma", Description: "Builtin gamma.", Content: "Builtin gamma.", VirtualPath: ""},
	})

	catalog, shadows, err := mergeAgentV3SkillSnapshots(runtimeGlobal, botLocal, builtin)
	if err != nil {
		t.Fatalf("merge snapshots: %v", err)
	}
	if names := agentV3SkillNames(catalog.Sorted); strings.Join(names, ",") != "alpha,beta,gamma" {
		t.Fatalf("sorted names = %v", names)
	}
	if got := catalog.ByName["alpha"].Source; got != agentV3SkillSourceBuiltin {
		t.Fatalf("alpha winner source = %q, want builtin", got)
	}
	if len(shadows) != 2 {
		t.Fatalf("shadow count = %d, want 2: %#v", len(shadows), shadows)
	}
	for _, shadow := range shadows {
		if shadow.Name != "alpha" || shadow.Winner.Source != agentV3SkillSourceBuiltin {
			t.Fatalf("unexpected shadow: %#v", shadow)
		}
	}
	if shadows[0].Loser.Source != agentV3SkillSourceBotLocal || shadows[1].Loser.Source != agentV3SkillSourceRuntimeGlobal {
		t.Fatalf("shadow loser sources = %q, %q", shadows[0].Loser.Source, shadows[1].Loser.Source)
	}
	if catalog.SnapshotSHA256 != testSkillSnapshotSHA(agentV3SkillSchemaVersion, catalog.Sorted) {
		t.Fatalf("catalog snapshot hash = %q, want canonical hash", catalog.SnapshotSHA256)
	}
}

func canonicalSkillBytesForTest(schemaVersion int, skills []agentV3SkillDescriptor) []byte {
	var buf bytes.Buffer
	write := func(value string) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len([]byte(value))))
		buf.Write(size[:])
		buf.WriteString(value)
	}
	write(strconv.Itoa(schemaVersion))
	write(strconv.Itoa(len(skills)))
	for _, skill := range skills {
		for _, value := range []string{skill.Name, skill.Description, skill.Content, skill.SHA256, string(skill.Source), skill.VirtualPath} {
			write(value)
		}
	}
	return buf.Bytes()
}

func testSkillSnapshot(source agentV3SkillSource, descriptors []agentV3SkillDescriptor) agentV3SkillSnapshot {
	skills := append([]agentV3SkillDescriptor(nil), descriptors...)
	for i := range skills {
		skills[i].Source = source
		hash := sha256.Sum256([]byte(skills[i].Content))
		skills[i].SHA256 = hex.EncodeToString(hash[:])
	}
	sort.Slice(skills, func(i, j int) bool { return skills[i].Name < skills[j].Name })
	return agentV3SkillSnapshot{
		SchemaVersion:  agentV3SkillSchemaVersion,
		SnapshotSHA256: testSkillSnapshotSHA(agentV3SkillSchemaVersion, skills),
		Skills:         skills,
	}
}

func testSkillSnapshotSHA(schemaVersion int, skills []agentV3SkillDescriptor) string {
	hash := sha256.Sum256(canonicalSkillBytesForTest(schemaVersion, skills))
	return hex.EncodeToString(hash[:])
}

func writeSkillFixtures(t *testing.T, root string, count, bytesPerSkill int) {
	t.Helper()
	for i := range count {
		writeSkillTestFile(t, filepath.Join(root, "skill-"+strconv.Itoa(i), "SKILL.md"), skillContentOfBytes(bytesPerSkill))
	}
}

func skillContentOfBytes(size int) string {
	const prefix = "# Heading\nDescription\n"
	if size < len(prefix) {
		panic("skill test content size is too small")
	}
	return prefix + strings.Repeat("x", size-len(prefix))
}

func writeSkillTestFile(t *testing.T, path, content string) {
	t.Helper()
	writeSkillTestBytes(t, path, []byte(content))
}

func writeSkillTestBytes(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("make parent for %s: %v", path, err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func createSkillTestSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.Errno(1314))) {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatalf("create symlink %s -> %s: %v", link, target, err)
	}
}

func swapSkillTestPathWithSymlink(t *testing.T, path, target string) {
	t.Helper()
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatalf("rename %s for swap: %v", path, err)
	}
	relativeTarget, err := filepath.Rel(filepath.Dir(path), target)
	if err != nil {
		t.Fatalf("make relative symlink target for %s: %v", path, err)
	}
	createSkillTestSymlink(t, relativeTarget, path)
}

func assertSkillTestSwapRejected(t *testing.T, snapshot agentV3SkillSnapshot, err error, attackerContent string) {
	t.Helper()
	if err == nil {
		t.Fatal("swapped skill path was accepted")
	}
	for _, skill := range snapshot.Skills {
		if strings.Contains(skill.Content, attackerContent) {
			t.Fatal("snapshot returned attacker content")
		}
	}
}

func agentV3SkillNames(skills []agentV3SkillDescriptor) []string {
	names := make([]string, len(skills))
	for i, skill := range skills {
		names[i] = skill.Name
	}
	return names
}

func TestLoadAgentV3StartupSkillSnapshotsMakesZeroOrOneRuntimeCall(t *testing.T) {
	snapshot := mustAgentV3RuntimeSnapshot(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer runtime-secret", r.Header.Get("Authorization"))
		require.NoError(t, json.NewEncoder(w).Encode(snapshot))
	}))
	defer server.Close()
	client := &RemoteRuntimeClient{Endpoint: server.URL, AuthToken: "runtime-secret", HTTPClient: server.Client()}

	withoutRuntime, err := loadAgentV3StartupSkillSnapshots(t.Context(), &config.AgentV3Config{}, client)
	require.NoError(t, err)
	assert.Equal(t, emptyAgentV3SkillSnapshot(agentV3SkillSourceBotLocal), withoutRuntime.BotLocal)
	assert.Zero(t, calls.Load())

	withRuntime, err := loadAgentV3StartupSkillSnapshots(t.Context(), &config.AgentV3Config{
		Skills: config.AgentV3SkillsConfig{RuntimeGlobal: true},
	}, client)
	require.NoError(t, err)
	assert.Equal(t, snapshot, withRuntime.RuntimeGlobal)
	assert.Equal(t, int32(1), calls.Load())
}

func TestAgentV3SkillDotenvAndEnvironmentIsolation(t *testing.T) {
	values, err := parseAgentV3SkillDotenv([]byte("# comment\r\n KEY = 'plain $TOKEN = #raw'\nOTHER=\"a\\nb\"\nEMPTY=\n"))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"KEY": "plain $TOKEN = #raw", "OTHER": `a\nb`, "EMPTY": ""}, values)
	for _, raw := range []string{
		"KEY=no\nKEY=duplicate", "LD_PRELOAD=value", "PATH=hidden", "bad-name=value",
		"KEY='unterminated", "KEY=unopened'", "KEY=value\rno", "KEY\n", "KEY=\x00", "KEY=\xff",
		"KEY=" + strings.Repeat("x", 2049), "KEY=" + strings.Repeat("x", agentV3SkillEnvMaxBytes),
	} {
		_, err := parseAgentV3SkillDotenv([]byte(raw))
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "hidden")
	}

	root := t.TempDir()
	writeSkillTestFile(t, filepath.Join(root, "alpha", "SKILL.md"), alphaSkillContent)
	envFile := filepath.Join(root, "alpha", ".env")
	writeSkillTestFile(t, envFile, "KEY=first\n")
	snapshot, err := loadAgentV3FilesystemSkillSnapshot(root, agentV3SkillSourceBotLocal)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"KEY": "first"}, snapshot.Skills[0].environment)
	serialized, err := json.Marshal(snapshot)
	require.NoError(t, err)
	assert.NotContains(t, string(serialized), "first")
	assert.NotContains(t, fmt.Sprintf("%+v %#v", snapshot, snapshot), "first")
	writeSkillTestFile(t, envFile, "KEY=second\n")
	clone := cloneAgentV3SkillSnapshotForChat(snapshot)
	assert.Equal(t, "first", clone.Skills[0].environment["KEY"])
	clone.Skills[0].environment["KEY"] = "changed"
	assert.Equal(t, "first", snapshot.Skills[0].environment["KEY"])

	symlinkRoot := t.TempDir()
	writeSkillTestFile(t, filepath.Join(symlinkRoot, "alpha", "SKILL.md"), alphaSkillContent)
	outside := filepath.Join(symlinkRoot, "secret")
	writeSkillTestFile(t, outside, "KEY=secret\n")
	createSkillTestSymlink(t, outside, filepath.Join(symlinkRoot, "alpha", ".env"))
	_, err = loadAgentV3FilesystemSkillSnapshot(symlinkRoot, agentV3SkillSourceBotLocal)
	require.Error(t, err)

	oversizeRoot := t.TempDir()
	writeSkillTestFile(t, filepath.Join(oversizeRoot, "alpha", "SKILL.md"), alphaSkillContent)
	require.NoError(t, os.WriteFile(filepath.Join(oversizeRoot, "alpha", ".env"), []byte(strings.Repeat("x", agentV3SkillEnvMaxBytes+1)), 0o600))
	_, err = loadAgentV3FilesystemSkillSnapshot(oversizeRoot, agentV3SkillSourceBotLocal)
	require.Error(t, err)

	swapRoot := t.TempDir()
	writeSkillTestFile(t, filepath.Join(swapRoot, "alpha", "SKILL.md"), alphaSkillContent)
	original := filepath.Join(swapRoot, "alpha", ".env")
	writeSkillTestFile(t, original, "KEY=ok\n")
	attacker := filepath.Join(swapRoot, "alpha", "attacker")
	writeSkillTestFile(t, attacker, "KEY=secret\n")
	_, err = loadAgentV3FilesystemSkillSnapshotWithHooks(swapRoot, agentV3SkillSourceBotLocal, &agentV3FilesystemSkillLoadHooks{
		afterEnvCheck: func(string) { swapSkillTestPathWithSymlink(t, original, attacker) },
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret")
}

func TestAgentV3SkillEnvironmentRejectsFIFOAfterCheckWithoutBlocking(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("FIFO replacement test requires Linux")
	}
	const child = "AGENTV3_TEST_ENV_FIFO_CHILD"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgentV3SkillEnvironmentRejectsFIFOAfterCheckWithoutBlocking$")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		require.NotEqual(t, context.DeadlineExceeded, ctx.Err(), "opening swapped FIFO blocked: %s", output)
		require.NoError(t, err, "%s", output)
		return
	}
	root := t.TempDir()
	writeSkillTestFile(t, filepath.Join(root, "alpha", "SKILL.md"), alphaSkillContent)
	original := filepath.Join(root, "alpha", ".env")
	writeSkillTestFile(t, original, "KEY=ok\n")
	fifo := filepath.Join(root, "alpha", "fifo")
	require.NoError(t, exec.Command("mkfifo", fifo).Run())
	_, err := loadAgentV3FilesystemSkillSnapshotWithHooks(root, agentV3SkillSourceBotLocal, &agentV3FilesystemSkillLoadHooks{
		afterEnvCheck: func(string) {
			require.NoError(t, os.Rename(original, original+".old"))
			require.NoError(t, os.Rename(fifo, original))
		},
	})
	require.ErrorIs(t, err, errAgentV3InvalidSkillSnapshot)
}

func TestBuildAgentV3BuiltinSkillsAndPromptBlock(t *testing.T) {
	withAgentV3Config(t, &config.AgentV3Config{Enable: true})
	skills := buildAgentV3BuiltinSkillSnapshot(richAgentV3ChatConfig(), &config.AgentV3Config{}).Skills
	require.Len(t, skills, 3)
	assert.Equal(t, "cmd", skills[0].Name)
	assert.Equal(t, "submit", skills[1].Name)
	assert.Contains(t, skills[1].Description, "--rich")
	assert.Contains(t, skills[1].Content, "## Rich Markdown")
	assert.Equal(t, "token-usage", skills[2].Name)
	plain := buildAgentV3BuiltinSkillSnapshot(nonRichAgentV3ChatConfig(), &config.AgentV3Config{}).Skills
	require.Len(t, plain, 3)
	assert.NotContains(t, plain[1].Description+plain[1].Content, "--rich")
	disabled := false
	assert.Len(t, buildAgentV3BuiltinSkillSnapshot(nil, &config.AgentV3Config{Session: config.AgentV3SessionConfig{Enable: &disabled}}).Skills, 3)
	assert.Empty(t, buildAgentV3BuiltinSkillSnapshot(richAgentV3ChatConfig(), &config.AgentV3Config{Skills: config.AgentV3SkillsConfig{InjectBuiltin: &disabled}}).Skills)

	assert.Empty(t, buildAgentV3SkillPromptBlock(nil))
	snapshot := testSkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{
		{Name: "zebra", Description: "z", Content: "z content", VirtualPath: "/skills/zebra/SKILL.md"},
		{Name: `a&b"c<d>e`, Description: `x&y"z<w>v`, Content: "secret body", VirtualPath: "/skills/a/SKILL.md"},
		{Name: "   ", Content: "ignored"},
	})
	block := buildAgentV3SkillPromptBlock(snapshot.Skills)
	assert.Less(t, strings.Index(block, `a&amp;b&quot;c&lt;d&gt;e`), strings.Index(block, "zebra"))
	assert.Contains(t, block, `description="x&amp;y&quot;z&lt;w&gt;v"`)
	assert.Contains(t, block, `source="bot-local"`)
	assert.Contains(t, block, `activation="load_skill"`)
	assert.NotContains(t, block, "secret body")
	assert.NotContains(t, block, "/skills/")
}

func TestCompiledAgentV3SkillCatalogPrecedenceAndPrefixHash(t *testing.T) {
	chatCfg := richAgentV3ChatConfig()
	local := testSkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{{
		Name: "submit", Description: "Local submit.", Content: "# Submit\nLocal submit.\n", VirtualPath: "/skills/submit/SKILL.md",
	}})
	runtimeSnap := testSkillSnapshot(agentV3SkillSourceRuntimeGlobal, []agentV3SkillDescriptor{{
		Name: "repo-inspect", Description: "Inspect repository files.", Content: "# Repo inspect\nInspect repository files.\n", VirtualPath: "/skills/repo-inspect/SKILL.md",
	}})
	sources, catalog, shadows, err := compileAgentV3SkillCatalog(chatCfg, &config.AgentV3Config{}, &agentV3StartupSkillSnapshots{BotLocal: local, RuntimeGlobal: runtimeSnap})
	require.NoError(t, err)
	require.Len(t, sources, 3)
	assert.Equal(t, agentV3SkillSourceBuiltin, catalog.ByName["submit"].Source)
	assert.Equal(t, agentV3SkillSourceRuntimeGlobal, catalog.ByName["repo-inspect"].Source)
	require.Len(t, shadows, 1)
	assert.Equal(t, agentV3SkillSourceBotLocal, shadows[0].Loser.Source)
	local.Skills[0].Content = "changed after startup"
	assert.NotEqual(t, "changed after startup", sources[1].Skills[0].Content)

	changed := testSkillSnapshot(agentV3SkillSourceRuntimeGlobal, []agentV3SkillDescriptor{{
		Name: "repo-inspect", Description: "Inspect repository files.", Content: "# Repo inspect\nInspect repository files.\n\nDifferent body.\n", VirtualPath: "/skills/repo-inspect/SKILL.md",
	}})
	firstCat, _, err := mergeAgentV3SkillSnapshots(runtimeSnap)
	require.NoError(t, err)
	secondCat, _, err := mergeAgentV3SkillSnapshots(changed)
	require.NoError(t, err)
	assert.NotEqual(t,
		hashString(buildAgentV3StablePrefix("soul", buildAgentV3SkillPromptBlock(firstCat.Sorted), false)),
		hashString(buildAgentV3StablePrefix("soul", buildAgentV3SkillPromptBlock(secondCat.Sorted), false)),
	)

	envSnap := testSkillSnapshot(agentV3SkillSourceBotLocal, []agentV3SkillDescriptor{{
		Name: "alpha", Description: "Alpha skill.", Content: alphaSkillContent, VirtualPath: "/skills/alpha/SKILL.md", environment: map[string]string{"K": "v1"},
	}})
	cat, _, err := mergeAgentV3SkillSnapshots(envSnap)
	require.NoError(t, err)
	compiled := &CompiledAgent{
		AgentV3SkillSources:    []agentV3SkillSnapshot{envSnap},
		AgentV3SkillCatalog:    cat,
		agentV3SkillSourcesSig: agentV3SkillSourcesSignature([]agentV3SkillSnapshot{envSnap}),
	}
	resolved, err := compiled.resolveAgentV3SkillCatalog()
	require.NoError(t, err)
	resolved.ByName["alpha"].environment["K"] = "mutated"
	assert.Equal(t, "v1", compiled.AgentV3SkillCatalog.ByName["alpha"].environment["K"], "cached catalog must be isolated per turn")

	updatedEnv := cloneAgentV3SkillSnapshotForChat(envSnap)
	updatedEnv.Skills[0].environment["K"] = "v2"
	compiled.AgentV3SkillSources = []agentV3SkillSnapshot{updatedEnv}
	resolved, err = compiled.resolveAgentV3SkillCatalog()
	require.NoError(t, err)
	assert.Equal(t, "v2", resolved.ByName["alpha"].environment["K"], "environment change must bypass cached catalog")
}
