package agentv3

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"csust-got/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}))
	return buf.Bytes()
}

func makeTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

type fakeWorkspaceRuntimeServer struct {
	mu              sync.Mutex
	files           map[string][]byte
	symlinks        map[string]bool
	maxOutputChars  int
	mutateAfter     map[string][]byte
	probeCount      map[string]int
	bashCalls       int
	readBytesCalls  int
	enableReadBytes bool
	server          *httptest.Server
}

var (
	fakeRuntimeProbePathRe = regexp.MustCompile(`p='([^']+)'`)
	fakeRuntimeDDRe        = regexp.MustCompile(`bs=(\d+)\s+skip=(\d+)\s+count=1`)
)

func newFakeWorkspaceRuntimeServer(t *testing.T, files map[string][]byte, maxOutputChars int) *fakeWorkspaceRuntimeServer {
	t.Helper()
	copied := make(map[string][]byte, len(files))
	for k, v := range files {
		cp := make([]byte, len(v))
		copy(cp, v)
		copied[k] = cp
	}
	f := &fakeWorkspaceRuntimeServer{
		files:          copied,
		symlinks:       make(map[string]bool),
		maxOutputChars: maxOutputChars,
		mutateAfter:    make(map[string][]byte),
		probeCount:     make(map[string]int),
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/read_bytes" {
			f.mu.Lock()
			enabled := f.enableReadBytes
			if !enabled {
				f.mu.Unlock()
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			f.readBytesCalls++
			f.mu.Unlock()

			var req runtimeReadBytesRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			if f.symlinks[req.Path] {
				f.mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"resolved path escapes namespace"}`))
				return
			}
			data, ok := f.files[req.Path]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"read_bytes failed: no such file"}`))
				return
			}
			if len(data) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"read_bytes failed: file is empty"}`))
				return
			}
			maxBytes := req.MaxBytes
			if maxBytes == 0 {
				maxBytes = 50 << 20
			}
			if int64(len(data)) > maxBytes {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = w.Write([]byte(`{"error":"read_bytes failed: file exceeds max_bytes"}`))
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		if r.URL.Path != "/v1/bash" {
			http.Error(w, "unexpected endpoint", http.StatusNotFound)
			return
		}
		var req runtimeBashRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.bashCalls++
		cmd := req.Command
		if f.storeBotCommands(cmd) {
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeBashResponse{})
			return
		}
		matchPath := fakeRuntimeProbePathRe.FindStringSubmatch(cmd)
		if len(matchPath) != 2 {
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 2, Stderr: "missing path"})
			return
		}
		targetPath := matchPath[1]
		if f.symlinks[targetPath] {
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 42, Stderr: "symlink escape"})
			return
		}
		data, ok := f.files[targetPath]
		if !ok {
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 1, Stderr: "no such file"})
			return
		}

		if strings.Contains(cmd, "sha256sum") {
			sum := sha256.Sum256(data)
			f.probeCount[targetPath]++
			if next, mutate := f.mutateAfter[targetPath]; mutate {
				f.files[targetPath] = next
				delete(f.mutateAfter, targetPath)
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeBashResponse{
				ExitCode: 0,
				Stdout:   strconv.Itoa(len(data)) + " " + hex.EncodeToString(sum[:]) + "\n",
			})
			return
		}

		ddMatch := fakeRuntimeDDRe.FindStringSubmatch(cmd)
		if len(ddMatch) != 3 {
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(runtimeBashResponse{ExitCode: 2, Stderr: "unexpected command"})
			return
		}
		bs, _ := strconv.Atoi(ddMatch[1])
		skip, _ := strconv.Atoi(ddMatch[2])
		start := bs * skip
		end := min(start+bs, len(data))
		var chunk []byte
		if start < len(data) {
			chunk = data[start:end]
		}
		encoded := base64.StdEncoding.EncodeToString(chunk)
		truncated := false
		if f.maxOutputChars > 0 && len(encoded) > f.maxOutputChars {
			encoded = encoded[:f.maxOutputChars]
			truncated = true
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(runtimeBashResponse{
			ExitCode:  0,
			Stdout:    encoded,
			Truncated: truncated,
		})
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeWorkspaceRuntimeServer) client(authToken string) *RemoteRuntimeClient {
	return &RemoteRuntimeClient{
		Endpoint:  f.server.URL,
		AuthToken: authToken,
	}
}

func TestNormalizeWorkspaceImagePathAndURI(t *testing.T) {
	validPaths := []struct {
		raw      string
		wantPath string
		wantMIME string
	}{
		{"/workspace/.tg_media/frames/f01_00m15s.jpg", "/workspace/.tg_media/frames/f01_00m15s.jpg", "image/jpeg"},
		{"/workspace/frames/grid.PNG", "/workspace/frames/grid.PNG", "image/png"},
		{"/workspace/a/b/c.webp", "/workspace/a/b/c.webp", "image/webp"},
		{"/workspace/pic.jpeg", "/workspace/pic.jpeg", "image/jpeg"},
	}
	for _, tc := range validPaths {
		gotPath, gotMIME, err := normalizeWorkspaceImagePath(tc.raw)
		require.NoError(t, err, tc.raw)
		assert.Equal(t, tc.wantPath, gotPath)
		assert.Equal(t, tc.wantMIME, gotMIME)
	}

	invalidPaths := []string{
		"",
		"/workspace/",
		"/workspace",
		"/etc/passwd.jpg",
		"/workspace/../etc/passwd.jpg",
		"/workspace/.tg_media/../../secret.jpg",
		"/workspace//frames/f01.jpg",
		"/workspace/frames/./f01.jpg",
		"/workspace/frames/f01.txt",
		"/workspace/frames/f01.mp4",
		"/workspace/frames/f01.jpg;id",
		"/workspace/frames/f01$(id).jpg",
		"/workspace/frames/a b.jpg",
		`/workspace\frames\f01.jpg`,
		"/workspace/frames/中文.jpg",
		"/workspace/frames/f01.jpg\n",
	}
	for _, raw := range invalidPaths {
		_, _, err := normalizeWorkspaceImagePath(raw)
		assert.ErrorIs(t, err, errWorkspaceImageInvalidPath, "expected rejection for %q", raw)
	}

	gotPath, gotMIME, err := parseWorkspaceImageURI("workspace://.tg_media/frames/f01_00m15s.jpg")
	require.NoError(t, err)
	assert.Equal(t, "/workspace/.tg_media/frames/f01_00m15s.jpg", gotPath)
	assert.Equal(t, "image/jpeg", gotMIME)

	for _, badURI := range []string{
		"https://example.com/a.jpg",
		"workspace:///etc/passwd.jpg",
		"workspace://../secret.jpg",
		"workspace://.tg_media/video.mp4",
	} {
		_, _, err := parseWorkspaceImageURI(badURI)
		assert.ErrorIs(t, err, errWorkspaceImageInvalidPath, "expected rejection for %q", badURI)
	}
}

func TestReadWorkspaceImageChunkedAndAdaptiveTruncation(t *testing.T) {
	// Create a noisy JPEG larger than 10KB so multi-chunk + adaptive halving is exercised.
	img := image.NewRGBA(image.Rect(0, 0, 320, 240))
	for y := range 240 {
		for x := range 320 {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*7 + y*13) % 256),
				G: uint8((x*17 + y*5) % 256),
				B: uint8((x*3 + y*29) % 256),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}))
	bigJPEG := buf.Bytes()
	require.Greater(t, len(bigJPEG), 10000)

	// Force server max_output_chars = 3000 so default 8192-byte chunk truncates and halves down to 2048.
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/.tg_media/frames/f01.jpg": bigJPEG,
	}, 3000)

	tc := &TurnContext{
		ChatID:        -1001,
		RuntimeClient: rt.client("rt-secret-token"),
	}
	got, err := readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/.tg_media/frames/f01.jpg", analyzeImageMaxSingleBytes)
	require.NoError(t, err)
	assert.Equal(t, "/workspace/.tg_media/frames/f01.jpg", got.Path)
	assert.Equal(t, "f01.jpg", got.Name)
	assert.Equal(t, "image/jpeg", got.MIME)
	assert.Equal(t, bigJPEG, got.Data)
}

func TestReadWorkspaceImageSecurityRejections(t *testing.T) {
	validPNG := makeTestPNG(t, 16, 16, color.RGBA{R: 10, G: 200, B: 30, A: 255})
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/fake.jpg":      []byte("not a real jpeg secret=abc"),
		"/workspace/empty.jpg":     {},
		"/workspace/symlink.jpg":   validPNG,
		"/workspace/toctou.png":    validPNG,
		"/workspace/oversized.png": validPNG,
	}, 12000)
	rt.symlinks["/workspace/symlink.jpg"] = true
	rt.mutateAfter["/workspace/toctou.png"] = makeTestPNG(t, 16, 16, color.RGBA{R: 250, G: 0, B: 0, A: 255})

	tc := &TurnContext{
		ChatID:        -1002,
		RuntimeClient: rt.client("rt-secret-xyz"),
	}

	_, err := readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/fake.jpg", analyzeImageMaxSingleBytes)
	assert.ErrorIs(t, err, errWorkspaceImageInvalidFormat)

	_, err = readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/empty.jpg", analyzeImageMaxSingleBytes)
	assert.ErrorIs(t, err, errWorkspaceImageEmpty)

	_, err = readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/symlink.jpg", analyzeImageMaxSingleBytes)
	assert.ErrorIs(t, err, errWorkspaceImageInvalidPath)

	_, err = readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/toctou.png", analyzeImageMaxSingleBytes)
	assert.ErrorIs(t, err, errWorkspaceImageIntegrity)

	_, err = readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/oversized.png", int64(len(validPNG)-1))
	assert.ErrorIs(t, err, errWorkspaceImageTooLarge)
}

func TestAnalyzeImageToolWorkspaceMultiImageAndLimits(t *testing.T) {
	f1 := makeTestJPEG(t, 24, 24, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	f2 := makeTestPNG(t, 24, 24, color.RGBA{R: 50, G: 50, B: 200, A: 255})
	rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{
		"/workspace/.tg_media/frames/f01_00m15s.jpg": f1,
		"/workspace/.tg_media/frames/f02_00m45s.png": f2,
	}, 12000)

	var capturedParts []map[string]any
	visionServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		require.Len(t, payload.Messages, 1)
		assert.Equal(t, "user", payload.Messages[0].Role)
		capturedParts = payload.Messages[0].Content

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"created": 1,
			"model":   "vision-test",
			"choices": []map[string]any{
				{
					"index":         0,
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"content": "00:15 红色标题页；00:45 蓝色架构图。",
					},
				},
			},
		})
	}))
	defer visionServer.Close()

	tc := &TurnContext{
		ChatID:        -1003,
		RuntimeClient: rt.client("secret-runtime-token"),
		Config: &config.AgentConfig{
			Model: &config.Model{
				Model:   "vision-test",
				BaseUrl: visionServer.URL,
				ApiKey:  "test-key",
			},
		},
	}

	tool := &analyzeImageTool{}
	out, err := tool.InvokableRun(WithTurnContext(t.Context(), tc), `{
		"workspace_paths": [
			"/workspace/.tg_media/frames/f01_00m15s.jpg",
			"/workspace/.tg_media/frames/f02_00m45s.png"
		],
		"labels": ["00:15 封面", "00:45 架构图"],
		"query": "按时间点总结关键画面"
	}`)
	require.NoError(t, err)
	assert.Contains(t, out, "00:15 红色标题页")
	// Expect: query text + [Image 1: label] + img1 + [Image 2: label] + img2 = 5 parts.
	require.Len(t, capturedParts, 5)
	assert.Equal(t, "text", capturedParts[0]["type"])
	assert.Equal(t, "按时间点总结关键画面", capturedParts[0]["text"])
	assert.Equal(t, "[Image 1: 00:15 封面]", capturedParts[1]["text"])
	assert.Equal(t, "image_url", capturedParts[2]["type"])
	img1URL := capturedParts[2]["image_url"].(map[string]any)["url"].(string)
	assert.True(t, strings.HasPrefix(img1URL, "data:image/jpeg;base64,"))
	assert.Equal(t, "[Image 2: 00:45 架构图]", capturedParts[3]["text"])
	assert.Equal(t, "image_url", capturedParts[4]["type"])
	img2URL := capturedParts[4]["image_url"].(map[string]any)["url"].(string)
	assert.True(t, strings.HasPrefix(img2URL, "data:image/png;base64,"))

	t.Run("too many workspace paths returns recoverable message", func(t *testing.T) {
		paths := make([]string, analyzeImageMaxWorkspaceFiles+1)
		for i := range paths {
			paths[i] = "/workspace/.tg_media/frames/f01_00m15s.jpg"
		}
		rawArgs, err := json.Marshal(analyzeImageArgs{WorkspacePaths: paths})
		require.NoError(t, err)
		msg, err := tool.InvokableRun(WithTurnContext(t.Context(), tc), string(rawArgs))
		require.NoError(t, err)
		assert.Contains(t, msg, "数量过多")
	})

	t.Run("path traversal returns recoverable message", func(t *testing.T) {
		msg, err := tool.InvokableRun(WithTurnContext(t.Context(), tc), `{"workspace_paths":["/workspace/../etc/passwd.jpg"]}`)
		require.NoError(t, err)
		assert.Contains(t, msg, "路径不合法")
	})
}

func TestReadWorkspaceImageUsesReadBytesAndSingleLegacyProbe(t *testing.T) {
	img := makeTestPNG(t, 16, 16, color.RGBA{R: 12, G: 34, B: 56, A: 255})

	t.Run("uses /v1/read_bytes without bash when supported", func(t *testing.T) {
		rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{"/workspace/pic.png": img}, 12000)
		rt.enableReadBytes = true
		tc := &TurnContext{ChatID: -1004, RuntimeClient: rt.client("rt-tok")}

		got, err := readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/pic.png", analyzeImageMaxSingleBytes)
		require.NoError(t, err)
		assert.Equal(t, img, got.Data)
		assert.Equal(t, "image/png", got.MIME)
		assert.Equal(t, 1, rt.readBytesCalls)
		assert.Zero(t, rt.bashCalls)
	})

	t.Run("legacy 404 fallback probes file only once", func(t *testing.T) {
		rt := newFakeWorkspaceRuntimeServer(t, map[string][]byte{"/workspace/pic.png": img}, 12000)
		tc := &TurnContext{ChatID: -1004, RuntimeClient: rt.client("rt-tok")}

		got, err := readWorkspaceImageFromRuntime(t.Context(), tc, "/workspace/pic.png", analyzeImageMaxSingleBytes)
		require.NoError(t, err)
		assert.Equal(t, img, got.Data)
		assert.Equal(t, 1, rt.probeCount["/workspace/pic.png"])
	})
}
