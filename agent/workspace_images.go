package agentv3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	workspaceImagePrefix            = "/workspace/"
	workspaceImageURIScheme         = "workspace://"
	workspaceImageMaxPathLen        = 256
	workspaceImageDefaultMaxOut     = 12000
	workspaceImageOutputMargin      = 256
	workspaceImageDefaultChunkBytes = 8192
	workspaceImageMinChunkBytes     = 256
	workspaceImageBashTimeout       = "15s"
	workspaceLegacyReadMaxBytes     = int64(2 * 1024 * 1024)

	analyzeImageMaxWorkspaceFiles = 8
	analyzeImageMaxSingleBytes    = int64(2 * 1024 * 1024)
	analyzeImageMaxTotalBytes     = int64(10 * 1024 * 1024)

	richMessageMaxWorkspaceImages  = 10
	richMessageMaxSingleImageBytes = int64(5 * 1024 * 1024)
	richMessageMaxTotalImageBytes  = int64(20 * 1024 * 1024)
)

var (
	workspaceImageSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	workspaceImageSHA256Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const (
	errWorkspaceImageInvalidPath       safeDomainError = "invalid workspace image path: must be under /workspace/, have only ASCII letters, digits, . _ - and end with .jpg, .jpeg, .png, or .webp"
	errWorkspaceImageTooMany           safeDomainError = "too many workspace images requested"
	errWorkspaceImageEmpty             safeDomainError = "workspace image file is empty"
	errWorkspaceImageTooLarge          safeDomainError = "workspace image file exceeds size limit"
	errWorkspaceImageTotalTooLarge     safeDomainError = "workspace images exceed total size limit"
	errWorkspaceImageInvalidFormat     safeDomainError = "workspace file is not a valid JPEG, PNG, or WebP image"
	errWorkspaceImageReadFailed        safeDomainError = "failed to read workspace file from runtime"
	errWorkspaceImageTruncated         safeDomainError = "workspace image chunk output truncated by runtime"
	errWorkspaceImageIntegrity         safeDomainError = "workspace image changed during read"
	errRuntimeReadBytesUpgradeRequired safeDomainError = "agent-runtime does not support /v1/read_bytes; files larger than 2 MiB require upgrading agent-runtime"
)

type workspaceFileStream struct {
	Body          io.ReadCloser
	ContentLength int64
}

type workspaceFile struct {
	Path   string
	Name   string
	Data   []byte
	SHA256 string
}

type workspaceImageFile struct {
	Path   string
	Name   string
	MIME   string
	Data   []byte
	SHA256 string
}

func (f workspaceImageFile) DataURI() string {
	return "data:" + f.MIME + ";base64," + base64.StdEncoding.EncodeToString(f.Data)
}

func normalizeWorkspacePath(raw string, allowHiddenSegments bool) (string, error) {
	if raw == "" || len(raw) > workspaceImageMaxPathLen {
		return "", errWorkspaceImageInvalidPath
	}
	if !strings.HasPrefix(raw, workspaceImagePrefix) || strings.HasSuffix(raw, "/") {
		return "", errWorkspaceImageInvalidPath
	}
	if strings.Contains(raw, `\`) || strings.Contains(raw, "..") {
		return "", errWorkspaceImageInvalidPath
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) || r > unicode.MaxASCII {
			return "", errWorkspaceImageInvalidPath
		}
	}

	rel := strings.TrimPrefix(raw, workspaceImagePrefix)
	segments := strings.Split(rel, "/")
	if len(segments) == 0 {
		return "", errWorkspaceImageInvalidPath
	}
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." || !workspaceImageSegmentPattern.MatchString(seg) {
			return "", errWorkspaceImageInvalidPath
		}
		if !allowHiddenSegments && strings.HasPrefix(seg, ".") {
			return "", errWorkspaceImageInvalidPath
		}
	}

	clean := path.Clean(raw)
	if clean != raw || !strings.HasPrefix(clean, workspaceImagePrefix) || clean == "/workspace" {
		return "", errWorkspaceImageInvalidPath
	}
	return clean, nil
}

func normalizeWorkspaceImagePath(raw string) (string, string, error) {
	clean, err := normalizeWorkspacePath(raw, true)
	if err != nil {
		return "", "", err
	}
	mimeType, ok := workspaceImageExtensionMIME(path.Ext(clean))
	if !ok {
		return "", "", errWorkspaceImageInvalidPath
	}
	return clean, mimeType, nil
}

func parseWorkspaceImageURI(rawURI string) (string, string, error) {
	if !strings.HasPrefix(rawURI, workspaceImageURIScheme) {
		return "", "", errWorkspaceImageInvalidPath
	}
	rel := strings.TrimPrefix(rawURI, workspaceImageURIScheme)
	if rel == "" || strings.HasPrefix(rel, "/") {
		return "", "", errWorkspaceImageInvalidPath
	}
	return normalizeWorkspaceImagePath(workspaceImagePrefix + rel)
}

func workspaceImageExtensionMIME(ext string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case stageMediaJPGExt, ".jpeg":
		return stageMediaPhotoMIME, true
	case stageMediaPNGExt:
		return stageMediaPNGMIME, true
	case stageMediaWebPExt:
		return stageMediaWebPMIME, true
	default:
		return "", false
	}
}

func detectWorkspaceImageMIME(data []byte) (string, bool) {
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return stageMediaPhotoMIME, true
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}):
		return stageMediaPNGMIME, true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return stageMediaWebPMIME, true
	default:
		return "", false
	}
}

func initialWorkspaceImageChunkBytes(client *RemoteRuntimeClient) int {
	maxOut := workspaceImageDefaultMaxOut
	if client != nil && client.MaxOutputChars > 0 && client.MaxOutputChars < maxOut {
		maxOut = client.MaxOutputChars
	}
	usable := maxOut - workspaceImageOutputMargin
	if usable <= 0 {
		return workspaceImageMinChunkBytes
	}
	maxRaw := (usable * 3) / 4
	chunk := workspaceImageDefaultChunkBytes
	for chunk > maxRaw && chunk > workspaceImageMinChunkBytes {
		chunk /= 2
	}
	if chunk < workspaceImageMinChunkBytes {
		return workspaceImageMinChunkBytes
	}
	return chunk
}

func readWorkspaceImagesFromRuntime(
	ctx context.Context,
	tc *TurnContext,
	paths []string,
	maxFiles int,
	maxSingleBytes int64,
	maxTotalBytes int64,
) ([]workspaceImageFile, error) {
	if len(paths) == 0 {
		return nil, errNoImageSource
	}
	if len(paths) > maxFiles {
		return nil, fmt.Errorf("%w (count=%d, max=%d)", errWorkspaceImageTooMany, len(paths), maxFiles)
	}
	if tc == nil || tc.RuntimeClient == nil {
		return nil, errRuntimeClientUnspecified
	}

	out := make([]workspaceImageFile, 0, len(paths))
	var totalBytes int64
	for _, p := range paths {
		remaining := maxTotalBytes - totalBytes
		if remaining <= 0 {
			return nil, fmt.Errorf("%w (max=%d)", errWorkspaceImageTotalTooLarge, maxTotalBytes)
		}
		limit := min(maxSingleBytes, remaining)
		img, err := readWorkspaceImageFromRuntime(ctx, tc, p, limit)
		if err != nil {
			if errors.Is(err, errWorkspaceImageTooLarge) && remaining < maxSingleBytes {
				return nil, fmt.Errorf("%w (max=%d)", errWorkspaceImageTotalTooLarge, maxTotalBytes)
			}
			return nil, workspaceFileError(p, err)
		}
		totalBytes += int64(len(img.Data))
		if totalBytes > maxTotalBytes {
			return nil, fmt.Errorf("%w (max=%d)", errWorkspaceImageTotalTooLarge, maxTotalBytes)
		}
		out = append(out, img)
	}
	return out, nil
}

// workspaceFileError names the file in an error that the model gets.
func workspaceFileError(file string, err error) error {
	if known, ok := errors.AsType[safeToolError](err); ok {
		return safeDetailError{cause: err, msg: file + ": " + known.safeToolMessage()}
	}
	return err
}

func openWorkspaceFileStreamFromRuntime(
	ctx context.Context,
	tc *TurnContext,
	cleanPath string,
	maxBytes int64,
) (workspaceFileStream, error) {
	if tc == nil || tc.RuntimeClient == nil {
		return workspaceFileStream{}, errRuntimeClientUnspecified
	}

	stream, err := tc.RuntimeClient.ReadFileStream(ctx, runtimeReadBytesRequest{
		runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
		Path:                 cleanPath,
		MaxBytes:             maxBytes,
	})
	if err == nil {
		if stream.ContentLength > maxBytes {
			_ = stream.Body.Close()
			return workspaceFileStream{}, fmt.Errorf("%w (file_size=%d, max=%d)", errWorkspaceImageTooLarge, stream.ContentLength, maxBytes)
		}
		if stream.ContentLength == 0 {
			_ = stream.Body.Close()
			return workspaceFileStream{}, errWorkspaceImageEmpty
		}
		return workspaceFileStream(stream), nil
	}
	if errors.Is(err, errRuntimeReadBytesTooLarge) {
		return workspaceFileStream{}, fmt.Errorf("%w (max=%d)", errWorkspaceImageTooLarge, maxBytes)
	}
	if !errors.Is(err, errRuntimeReadBytesNotSupported) {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "file is empty") {
			return workspaceFileStream{}, errWorkspaceImageEmpty
		}
		if strings.Contains(lower, "escapes namespace") || strings.Contains(lower, "symbolic link") {
			return workspaceFileStream{}, errWorkspaceImageInvalidPath
		}
		return workspaceFileStream{}, err
	}

	// Backward compatibility with older agent-runtime versions lacking /v1/read_bytes:
	// probe size first, fall back to chunked bash read only for files <= 2 MiB.
	size, expectedSHA, probeErr := probeWorkspaceFileInRuntime(ctx, tc, cleanPath)
	if probeErr != nil {
		return workspaceFileStream{}, probeErr
	}
	if size <= 0 {
		return workspaceFileStream{}, errWorkspaceImageEmpty
	}
	if size > maxBytes {
		return workspaceFileStream{}, fmt.Errorf("%w (file_size=%d, max=%d)", errWorkspaceImageTooLarge, size, maxBytes)
	}
	if size > workspaceLegacyReadMaxBytes {
		return workspaceFileStream{}, fmt.Errorf("%w (file_size=%d)", errRuntimeReadBytesUpgradeRequired, size)
	}
	file, readErr := readWorkspaceFileFromRuntime(ctx, tc, cleanPath, size, expectedSHA, maxBytes)
	if readErr != nil {
		return workspaceFileStream{}, readErr
	}
	return workspaceFileStream{
		Body:          io.NopCloser(bytes.NewReader(file.Data)),
		ContentLength: int64(len(file.Data)),
	}, nil
}

func readWorkspaceFileFromRuntime(
	ctx context.Context,
	tc *TurnContext,
	cleanPath string,
	size int64,
	expectedSHA string,
	maxBytes int64,
) (workspaceFile, error) {
	if tc == nil || tc.RuntimeClient == nil {
		return workspaceFile{}, errRuntimeClientUnspecified
	}
	if size <= 0 {
		return workspaceFile{}, errWorkspaceImageEmpty
	}
	if size > maxBytes {
		return workspaceFile{}, fmt.Errorf("%w (file_size=%d, max=%d)", errWorkspaceImageTooLarge, size, maxBytes)
	}

	chunkSize := initialWorkspaceImageChunkBytes(tc.RuntimeClient)
	buf := make([]byte, 0, size)
	hasher := sha256.New()
	var offset int64
	for offset < size {
		skip := offset / int64(chunkSize)
		cmd := buildWorkspaceFileReadChunkCommand(cleanPath, chunkSize, skip)
		resp, bashErr := tc.RuntimeClient.Bash(ctx, runtimeBashRequest{
			runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
			Command:              cmd,
			Timeout:              workspaceImageBashTimeout,
		})
		if bashErr != nil {
			return workspaceFile{}, safeRuntimeError(bashErr, errWorkspaceImageReadFailed)
		}
		if resp.Error != "" {
			return workspaceFile{}, safeRuntimeMessage(resp.Error, errWorkspaceImageReadFailed, tc.RuntimeClient)
		}
		if resp.ExitCode != 0 {
			return workspaceFile{}, workspaceFileExitError(resp, tc.RuntimeClient)
		}
		if resp.Truncated {
			if chunkSize > workspaceImageMinChunkBytes {
				chunkSize /= 2
				continue
			}
			return workspaceFile{}, errWorkspaceImageTruncated
		}

		encoded := strings.TrimSpace(resp.Stdout)
		decoded, decErr := base64.StdEncoding.DecodeString(encoded)
		if decErr != nil {
			return workspaceFile{}, fmt.Errorf("%w: invalid base64 payload", errWorkspaceImageReadFailed)
		}
		if len(decoded) == 0 {
			return workspaceFile{}, errWorkspaceImageIntegrity
		}
		if offset+int64(len(decoded)) > size || offset+int64(len(decoded)) > maxBytes {
			return workspaceFile{}, errWorkspaceImageIntegrity
		}
		buf = append(buf, decoded...)
		_, _ = hasher.Write(decoded)
		offset += int64(len(decoded))
	}

	if int64(len(buf)) != size {
		return workspaceFile{}, errWorkspaceImageIntegrity
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA != expectedSHA {
		return workspaceFile{}, errWorkspaceImageIntegrity
	}

	return workspaceFile{
		Path:   cleanPath,
		Name:   path.Base(cleanPath),
		Data:   buf,
		SHA256: actualSHA,
	}, nil
}

func readWorkspaceImageFromRuntime(
	ctx context.Context,
	tc *TurnContext,
	rawPath string,
	maxBytes int64,
) (workspaceImageFile, error) {
	if tc == nil || tc.RuntimeClient == nil {
		return workspaceImageFile{}, errRuntimeClientUnspecified
	}
	cleanPath, _, err := normalizeWorkspaceImagePath(rawPath)
	if err != nil {
		return workspaceImageFile{}, err
	}
	stream, err := openWorkspaceFileStreamFromRuntime(ctx, tc, cleanPath, maxBytes)
	if err != nil {
		return workspaceImageFile{}, err
	}
	defer func() { _ = stream.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(photoContextReader{ctx: ctx, reader: stream.Body}, maxBytes+1))
	if err != nil {
		return workspaceImageFile{}, safeRuntimeError(err, errWorkspaceImageReadFailed)
	}
	if len(data) == 0 {
		return workspaceImageFile{}, errWorkspaceImageEmpty
	}
	if int64(len(data)) > maxBytes {
		return workspaceImageFile{}, fmt.Errorf("%w (file_size>%d, max=%d)", errWorkspaceImageTooLarge, maxBytes, maxBytes)
	}
	mimeType, ok := detectWorkspaceImageMIME(data)
	if !ok {
		return workspaceImageFile{}, errWorkspaceImageInvalidFormat
	}

	sum := sha256.Sum256(data)
	return workspaceImageFile{
		Path:   cleanPath,
		Name:   path.Base(cleanPath),
		MIME:   mimeType,
		Data:   data,
		SHA256: hex.EncodeToString(sum[:]),
	}, nil
}

func probeWorkspaceFileInRuntime(ctx context.Context, tc *TurnContext, cleanPath string) (int64, string, error) {
	cmd := buildWorkspaceFileProbeCommand(cleanPath)
	resp, err := tc.RuntimeClient.Bash(ctx, runtimeBashRequest{
		runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
		Command:              cmd,
		Timeout:              workspaceImageBashTimeout,
	})
	if err != nil {
		return 0, "", safeRuntimeError(err, errWorkspaceImageReadFailed)
	}
	if resp.Error != "" {
		return 0, "", safeRuntimeMessage(resp.Error, errWorkspaceImageReadFailed, tc.RuntimeClient)
	}
	if resp.ExitCode != 0 {
		return 0, "", workspaceFileExitError(resp, tc.RuntimeClient)
	}
	fields := strings.Fields(strings.TrimSpace(resp.Stdout))
	if len(fields) != 2 {
		return 0, "", fmt.Errorf("%w: unexpected metadata output", errWorkspaceImageReadFailed)
	}
	size, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || size < 0 {
		return 0, "", fmt.Errorf("%w: invalid file size", errWorkspaceImageReadFailed)
	}
	sha := strings.ToLower(fields[1])
	if !workspaceImageSHA256Pattern.MatchString(sha) {
		return 0, "", fmt.Errorf("%w: invalid sha256", errWorkspaceImageReadFailed)
	}
	return size, sha, nil
}

func buildWorkspaceFileProbeCommand(cleanPath string) string {
	return "set -e; p='" + cleanPath + `'; [ ! -L "$p" ] && [ -f "$p" ]; real="$(realpath -e -- "$p")"; case "$real" in /workspace/*) ;; *) exit 42 ;; esac; set -- $(sha256sum -- "$p"); printf '%s %s\n' "$(wc -c < "$p")" "$1"`
}

func buildWorkspaceFileReadChunkCommand(cleanPath string, chunkBytes int, skip int64) string {
	return "set -e; p='" + cleanPath + `'; [ ! -L "$p" ] && [ -f "$p" ]; real="$(realpath -e -- "$p")"; case "$real" in /workspace/*) ;; *) exit 42 ;; esac; dd if="$p" bs=` + strconv.Itoa(chunkBytes) + " skip=" + strconv.FormatInt(skip, 10) + ` count=1 2>/dev/null | base64 | tr -d '\r\n'`
}

func workspaceFileExitError(resp runtimeBashResponse, runtime *RemoteRuntimeClient) error {
	if resp.ExitCode == 42 {
		return errWorkspaceImageInvalidPath
	}
	detail := strings.TrimSpace(resp.Stderr)
	if detail == "" {
		detail = strings.TrimSpace("exit_code=" + strconv.Itoa(resp.ExitCode) + " " + resp.Termination)
	}
	return safeRuntimeMessage(detail, errWorkspaceImageReadFailed, runtime)
}
