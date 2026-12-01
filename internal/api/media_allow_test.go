package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	incusclient "github.com/lxc/incus/v7/client"
	incusapi "github.com/lxc/incus/v7/shared/api"
	"github.com/stretchr/testify/require"

	"github.com/FuturFusion/incus-redfish-proxy/internal/api"
	"github.com/FuturFusion/incus-redfish-proxy/internal/api/mock"
	"github.com/FuturFusion/incus-redfish-proxy/internal/profile"
	"github.com/FuturFusion/incus-redfish-proxy/internal/util/testing/boom"
)

func patchInsertProfile() profile.Profile {
	p := profile.Default()
	p.VirtualMedia.Insert = profile.MediaInsertPatch
	p.VirtualMedia.Locations = []profile.MediaLocation{profile.MediaLocationManagers, profile.MediaLocationSystems}

	return p
}

func TestRedfishServer_VirtualMediaAllow(t *testing.T) {
	t.Parallel()

	const (
		managerCollection = "/redfish/v1/Managers/bmc1/VirtualMedia"
		systemCollection  = systemPath + "/VirtualMedia"
	)

	withInsert := func(insert profile.MediaInsert) profile.Profile {
		p := patchInsertProfile()
		p.VirtualMedia.Insert = insert

		return p
	}

	withOverlay := patchInsertProfile()
	withOverlay.Overlay = map[string]map[string]any{systemCollection + "/CD": {"Name": "Overlay"}}

	onlyManagers := patchInsertProfile()
	onlyManagers.VirtualMedia.Locations = []profile.MediaLocation{profile.MediaLocationManagers}

	stopped := fakeIncus(incusapi.Instance{Status: "Stopped"})
	failing := &mock.IncusClientMock{
		GetInstanceFunc: func(string) (*incusapi.Instance, string, error) {
			return nil, "", boom.Error
		},
	}

	tests := []struct {
		name    string
		client  api.IncusClient
		profile profile.Profile
		method  string
		path    string

		wantStatus int
		wantAllow  []string
	}{
		{name: "manager", client: stopped, profile: patchInsertProfile(), method: http.MethodGet, path: managerCollection + "/CD", wantStatus: http.StatusOK, wantAllow: []string{"GET, HEAD, PATCH"}},
		{name: "system", client: stopped, profile: patchInsertProfile(), method: http.MethodGet, path: systemCollection + "/CD", wantStatus: http.StatusOK, wantAllow: []string{"GET, HEAD, PATCH"}},
		{name: "overlay", client: stopped, profile: withOverlay, method: http.MethodGet, path: systemCollection + "/CD", wantStatus: http.StatusOK, wantAllow: []string{"GET, HEAD, PATCH"}},
		{name: "HEAD of the manager device works", client: stopped, profile: patchInsertProfile(), method: http.MethodHead, path: managerCollection + "/CD", wantStatus: http.StatusOK, wantAllow: []string{"GET, HEAD, PATCH"}},
		{name: "HEAD of the system device works", client: stopped, profile: patchInsertProfile(), method: http.MethodHead, path: systemCollection + "/CD", wantStatus: http.StatusOK, wantAllow: []string{"GET, HEAD, PATCH"}},
		{name: "manager collection", client: stopped, profile: patchInsertProfile(), method: http.MethodGet, path: managerCollection, wantStatus: http.StatusOK, wantAllow: nil},
		{name: "system collection", client: stopped, profile: patchInsertProfile(), method: http.MethodGet, path: systemCollection, wantStatus: http.StatusOK, wantAllow: nil},
		{name: "standard insert", client: stopped, profile: withInsert(profile.MediaInsertStandard), method: http.MethodGet, path: systemCollection + "/CD", wantStatus: http.StatusOK, wantAllow: nil},
		{name: "OEM insert", client: stopped, profile: withInsert(profile.MediaInsertOEM), method: http.MethodGet, path: systemCollection + "/CD", wantStatus: http.StatusOK, wantAllow: nil},
		{name: "error - unknown manager device", client: stopped, profile: patchInsertProfile(), method: http.MethodGet, path: managerCollection + "/other", wantStatus: http.StatusNotFound, wantAllow: nil},
		{name: "error - unknown system device", client: stopped, profile: patchInsertProfile(), method: http.MethodGet, path: systemCollection + "/other", wantStatus: http.StatusNotFound, wantAllow: nil},
		{name: "error - hidden location", client: stopped, profile: onlyManagers, method: http.MethodGet, path: systemCollection + "/CD", wantStatus: http.StatusNotFound, wantAllow: nil},
		{name: "error - manager device, Incus fails", client: failing, profile: patchInsertProfile(), method: http.MethodGet, path: managerCollection + "/CD", wantStatus: http.StatusInternalServerError, wantAllow: nil},
		{name: "error - system device, Incus fails", client: failing, profile: patchInsertProfile(), method: http.MethodGet, path: systemCollection + "/CD", wantStatus: http.StatusInternalServerError, wantAllow: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Run test
			status, header := rawRequest(t, tc.client, tc.method, tc.path, api.WithProfile(tc.profile))

			// Assert
			require.Equal(t, tc.wantStatus, status, "the status of %s %s", tc.method, tc.path)
			require.Equal(t, tc.wantAllow, header.Values("Allow"), "the Allow header of %s %s", tc.method, tc.path)
		})
	}
}

func TestRedfishServer_VirtualMediaPatchWithoutAllow(t *testing.T) {
	t.Parallel()

	for _, path := range []string{virtualMediaPath, systemPath + "/VirtualMedia/CD"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			// Setup
			p := patchInsertProfile()
			p.Responses.Patch = profile.ResourcePatchResponseResource

			client := setup(t, fakeIncus(incusapi.Instance{Status: "Stopped", InstancePut: incusapi.InstancePut{
				Devices: incusapi.DevicesMap{"boot-media": {"type": "disk"}},
			}}), api.WithProfile(p))

			// Run test
			resp, err := client.Patch(path, map[string]any{"Image": nil, "Inserted": false})

			// Assert
			require.NoError(t, err, "eject the media with a PATCH")

			defer resp.Body.Close()

			body := map[string]any{}
			err = json.NewDecoder(resp.Body).Decode(&body)
			require.NoError(t, err, "decode the body")
			require.Equal(t, http.StatusOK, resp.StatusCode, "the PATCH succeeds")
			require.Equal(t, path, body["@odata.id"], "the answer is the changed resource")
			require.Equal(t, false, body["Inserted"], "the answer shows the ejected media")
			require.Empty(t, resp.Header.Values("Allow"), "like on the recorded BMC, the answer to a PATCH does not have the Allow header")
		})
	}
}

func TestRedfishServer_VirtualMediaPatchReadFails(t *testing.T) {
	t.Parallel()

	// Setup
	p := patchInsertProfile()
	p.Responses.Patch = profile.ResourcePatchResponseResource

	incusClient := fakeIncus(incusapi.Instance{Status: "Stopped", InstancePut: incusapi.InstancePut{
		Devices: incusapi.DevicesMap{"boot-media": {"type": "disk"}},
	}})

	var updated atomic.Bool

	getInstance := incusClient.GetInstanceFunc
	incusClient.GetInstanceFunc = func(name string) (*incusapi.Instance, string, error) {
		if updated.Load() {
			return nil, "", boom.Error
		}

		return getInstance(name)
	}

	updateInstance := incusClient.UpdateInstanceFunc
	incusClient.UpdateInstanceFunc = func(name string, put incusapi.InstancePut, etag string) (incusclient.Operation, error) {
		op, err := updateInstance(name, put, etag)
		updated.Store(err == nil)

		return op, err
	}

	server := httptest.NewServer(api.NewHandler("test-instance", incusClient, api.WithProfile(p)))
	t.Cleanup(server.Close)

	// gofish hides the headers of an error answer.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, server.URL+virtualMediaPath, strings.NewReader(`{"Image": null, "Inserted": false}`))
	require.NoError(t, err, "build the request")
	req.Header.Set("Content-Type", "application/json")

	// Run test
	resp, err := server.Client().Do(req)

	// Assert
	require.Equal(t, doneAnswer{status: http.StatusInternalServerError, messageID: "Base.1.18.InternalError", inError: true}, doneAnswerOf(t, resp, err), "the failed read is a Redfish error")
	require.Empty(t, resp.Header.Values("Allow"), "the error answer does not have the Allow header")

	instance, _, err := getInstance("test-instance")
	require.NoError(t, err, "read the instance")
	require.NotContains(t, instance.Devices, "boot-media", "the eject happens before the failed read")
}
