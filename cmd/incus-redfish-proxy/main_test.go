package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string

		assertErr    require.ErrorAssertionFunc
		assertStdout func(t *testing.T, got string)
		assertStderr func(t *testing.T, got string)
	}{
		{
			name:         "help",
			args:         []string{"--help"},
			assertErr:    require.NoError,
			assertStdout: contains("Usage: incus-redfish-proxy [flags] <instance-name>"),
			assertStderr: empty,
		},
		{
			name:         "help shorthand",
			args:         []string{"-h"},
			assertErr:    require.NoError,
			assertStdout: contains("Usage: incus-redfish-proxy [flags] <instance-name>"),
			assertStderr: empty,
		},
		{
			name:         "list profiles",
			args:         []string{"--list-profiles"},
			assertErr:    require.NoError,
			assertStdout: contains("generic\t"),
			assertStderr: empty,
		},
		{
			name: "missing instance name",
			args: []string{},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "missing argument: instance-name", a...)
			},
			assertStdout: empty,
			assertStderr: contains("Usage: incus-redfish-proxy"),
		},
		{
			name: "empty instance name",
			args: []string{"--listen", "127.0.0.1:0", ""},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "instance name must not be empty", a...)
			},
			assertStdout: empty,
			assertStderr: empty,
		},
		{
			name: "image insecure",
			args: []string{"--listen", "127.0.0.1:0", "--image-insecure", ""},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "instance name must not be empty", a...)
			},
			assertStdout: empty,
			assertStderr: contains("warning: the certificates of HTTPS image servers are not verified"),
		},
		{
			name: "unknown flag",
			args: []string{"--unknown"},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "unknown flag", a...)
			},
			assertStdout: empty,
			assertStderr: contains("Usage: incus-redfish-proxy"),
		},
		{
			name: "invalid timing scale",
			args: []string{"--timing-scale", "abc", "instance"},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "invalid argument", a...)
			},
			assertStdout: empty,
			assertStderr: contains("Usage: incus-redfish-proxy"),
		},
		{
			name: "negative timing scale",
			args: []string{"--listen", "127.0.0.1:0", "--timing-scale", "-1", "instance"},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "timing.scale -1 must be a finite number greater than 0", a...)
			},
			assertStdout: empty,
			assertStderr: empty,
		},
		{
			name: "unknown profile",
			args: []string{"--listen", "127.0.0.1:0", "--profile", "unknown", "instance"},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "load profile", a...)
			},
			assertStdout: empty,
			assertStderr: empty,
		},
		{
			name: "invalid listen address",
			args: []string{"--listen", "invalid", "instance"},
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "listen: ", a...)
			},
			assertStdout: empty,
			assertStderr: empty,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			var stdout, stderr strings.Builder

			// Run test
			err := run(t.Context(), tc.args, &stdout, &stderr)

			// Assert
			tc.assertErr(t, err, "the error of run")
			tc.assertStdout(t, stdout.String())
			tc.assertStderr(t, stderr.String())
		})
	}
}

func TestInsecureImageClient(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		client *http.Client

		assertErr  require.ErrorAssertionFunc
		wantImages int
	}{
		{
			name:   "default client",
			client: http.DefaultClient,
			assertErr: func(tt require.TestingT, err error, a ...any) {
				require.ErrorContains(tt, err, "failed to verify certificate", a...)
			},
			wantImages: 0,
		},
		{
			name:       "insecure client",
			client:     insecureImageClient(),
			assertErr:  require.NoError,
			wantImages: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			images := make(chan struct{}, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				images <- struct{}{}
			}))
			// The refused handshake is expected.
			server.Config.ErrorLog = log.New(io.Discard, "", 0)
			server.StartTLS()
			t.Cleanup(server.Close)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, server.URL, nil)
			require.NoError(t, err, "create the request")

			// Run test
			_, err = tc.client.Do(req) //nolint:bodyclose // The answer to HEAD has no body.

			// Assert
			tc.assertErr(t, err, "the error of the download")
			require.Len(t, images, tc.wantImages, "downloaded images")
		})
	}
}

func TestInsecureImageClient_KeepsDefaults(t *testing.T) {
	t.Parallel()

	// Run test
	client := insecureImageClient()

	// Assert
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok, "the client uses an HTTP transport")
	require.NotSame(t, http.DefaultTransport, transport, "the default transport stays unchanged")
	require.NotNil(t, transport.Proxy, "the client still uses the proxy of the environment")
	require.True(t, transport.ForceAttemptHTTP2, "the client still uses HTTP/2")
}

func empty(t *testing.T, got string) {
	t.Helper()

	require.Empty(t, got, "output stream")
}

func contains(want string) func(t *testing.T, got string) {
	return func(t *testing.T, got string) {
		t.Helper()

		require.Contains(t, got, want, "output stream")
	}
}
