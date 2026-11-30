package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)

	t.Cleanup(func() { _ = root.Close() })

	return root
}

func TestWriteResource_ReadResource_RoundTrip(t *testing.T) {
	root := openRoot(t, t.TempDir())
	dir := filepath.Join("redfish", "v1")

	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("Link", "</redfish/v1/Systems/1/NetworkInterfaces>; path=/NetworkInterfaces")

	body := map[string]any{
		"@odata.id": "/redfish/v1/Systems/1",
		"Name":      "System 1",
	}

	err := writeResource(root, dir, body, header)
	require.NoError(t, err)

	gotBody, gotHeader, ok, err := readResource(root, dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, body, gotBody)
	require.Equal(t, header.Get("Content-Type"), gotHeader.Get("Content-Type"))
	require.Equal(t, header.Get("Link"), gotHeader.Get("Link"))
}

func TestReadResource_NotYetScraped(t *testing.T) {
	root := openRoot(t, t.TempDir())
	dir := filepath.Join("redfish", "v1")

	body, header, ok, err := readResource(root, dir)
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, body)
	require.Nil(t, header)
}

func TestWriteNotFoundMarker_ReadNotFoundMarker_RoundTrip(t *testing.T) {
	root := openRoot(t, t.TempDir())
	dir := filepath.Join("redfish", "v1")

	notFound, err := readNotFoundMarker(root, dir)
	require.NoError(t, err)
	require.False(t, notFound)

	err = writeNotFoundMarker(root, dir)
	require.NoError(t, err)

	notFound, err = readNotFoundMarker(root, dir)
	require.NoError(t, err)
	require.True(t, notFound)
}

func TestReadResource_CorruptIndexJSON(t *testing.T) {
	root := openRoot(t, t.TempDir())
	dir := filepath.Join("redfish", "v1")

	err := writeResource(root, dir, map[string]any{"@odata.id": "/redfish/v1/"}, http.Header{})
	require.NoError(t, err)

	err = root.WriteFile(filepath.Join(dir, "index.json"), []byte("not valid json"), 0o600)
	require.NoError(t, err)

	_, _, ok, err := readResource(root, dir)
	require.Error(t, err)
	require.False(t, ok)
}

func TestOutput_RejectsSymlinkOutsideRoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		call func(root *os.Root, dir string) error
	}{
		{
			name: "write resource",
			call: func(root *os.Root, dir string) error {
				return writeResource(root, dir, map[string]any{"Name": "changed"}, http.Header{})
			},
		},
		{
			name: "write 404 marker",
			call: writeNotFoundMarker,
		},
		{
			name: "read resource",
			call: func(root *os.Root, dir string) error {
				_, _, _, err := readResource(root, dir)

				return err
			},
		},
		{
			name: "read 404 marker",
			call: func(root *os.Root, dir string) error {
				_, err := readNotFoundMarker(root, dir)

				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			outDir := t.TempDir()
			outsideDir := t.TempDir()
			files := []string{"headers.json", notFoundMarkerName, "index.json"}

			for _, name := range files {
				require.NoError(t, os.WriteFile(filepath.Join(outsideDir, name), []byte(`{}`), 0o600))
			}

			require.NoError(t, os.Symlink(outsideDir, filepath.Join(outDir, "redfish")))

			root := openRoot(t, outDir)

			// Run test
			err := tc.call(root, "redfish")

			// Assert
			require.ErrorContains(t, err, "path escapes from parent")

			for _, name := range files {
				content, err := os.ReadFile(filepath.Join(outsideDir, name))
				require.NoError(t, err)
				require.Equal(t, `{}`, string(content), "%s must not change", name)
			}

			entries, err := os.ReadDir(outsideDir)
			require.NoError(t, err)
			require.Len(t, entries, len(files), "no file must be created outside the root")
		})
	}
}
