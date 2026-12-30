package agentv3

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIssue891_StatusProbeFailureIsNotEnvCapability(t *testing.T) {
	t.Run("transport error", func(t *testing.T) {
		client := &RemoteRuntimeClient{
			Endpoint:   "http://127.0.0.1:1",
			HTTPClient: &http.Client{},
		}
		err := client.checkRuntimeEnvCapability(context.Background())
		require.Error(t, err)
		require.False(t, errors.Is(err, errRuntimeEnvCapability), "network probe failure must not be errRuntimeEnvCapability, got %v", err)
		require.NotContains(t, err.Error(), "does not support Bash environment version 1")
	})

	t.Run("http 503", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("{\"ok\":false}"))
		}))
		t.Cleanup(srv.Close)
		client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
		err := client.checkRuntimeEnvCapability(context.Background())
		require.Error(t, err)
		require.False(t, errors.Is(err, errRuntimeEnvCapability), "HTTP 503 must not be errRuntimeEnvCapability, got %v", err)
		require.NotContains(t, err.Error(), "does not support Bash environment version 1")
	})

	t.Run("real capability mismatch still uses errRuntimeEnvCapability", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"ok\":true,\"runtime_env\":false,\"bash_env_version\":0}"))
		}))
		t.Cleanup(srv.Close)
		client := &RemoteRuntimeClient{Endpoint: srv.URL, HTTPClient: srv.Client()}
		err := client.checkRuntimeEnvCapability(context.Background())
		require.ErrorIs(t, err, errRuntimeEnvCapability)
	})
}
