package api

import (
	"bytes"
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	incusclient "github.com/lxc/incus/v7/client"
	incusapi "github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/uefi"
	incusutil "github.com/lxc/incus/v7/shared/util"

	"github.com/FuturFusion/incus-redfish-proxy/internal/profile"
)

type IncusClient interface {
	GetServer() (server *incusapi.Server, ETag string, err error)
	GetServerResources() (resources *incusapi.Resources, err error)
	HasExtension(extension string) (exists bool)
	UseTarget(name string) (client incusclient.InstanceServer)

	GetInstance(name string) (*incusapi.Instance, string, error)
	UpdateInstance(name string, instance incusapi.InstancePut, ETag string) (op incusclient.Operation, err error)
	GetInstanceState(name string) (*incusapi.InstanceState, string, error)
	UpdateInstanceState(name string, state incusapi.InstanceStatePut, ETag string) (op incusclient.Operation, err error)
	GetInstanceLogfile(name string, filename string) (content io.ReadCloser, err error)
	GetInstanceConsoleLog(instanceName string, args *incusclient.InstanceConsoleLogArgs) (content io.ReadCloser, err error)

	GetInstanceNVRAMGUID(name string, guid string) (vars map[string]*incusapi.InstanceNVRAMVariable, err error)
	GetInstanceNVRAMGUIDVar(name string, guid string, varName string) (resp *incusapi.InstanceNVRAMVariable, ETag string, err error)
	UpdateInstanceNVRAMGUIDVar(name string, guid string, varName string, data incusapi.InstanceNVRAMVariablePut, ETag string) error
	DeleteInstanceNVRAMGUIDVar(name string, guid string, varName string) error

	CreateStoragePoolVolumeFromISO(pool string, args incusclient.StorageVolumeBackupArgs) (op incusclient.Operation, err error)
	DeleteStoragePoolVolume(pool string, volType string, name string) (err error)
}

type IncusOperation = incusclient.Operation

type redfishServer struct {
	instanceName string
	client       IncusClient
	httpClient   *http.Client
	ctx          context.Context
	events       EventSource
	resets       *resetTracker
	eventLog     *systemEventLog
	busyReads    *busyCounter

	databaseRefresh *databaseRefresh

	unreachableWindow *unreachableWindow
	keyResetView      *keyResetView
	tasks             *taskRegistry
	profile           profile.Profile
	bios              biosStore

	// powerMu serializes the resets and the power hooks, which apply the staged BIOS attributes.
	powerMu *sync.Mutex

	// mediaMu serializes the inserts and ejects of the virtual media, they share the mount point and the volume.
	mediaMu *sync.Mutex

	// A reset in the background holds resetMu while it runs.
	resetMu *sync.Mutex

	mediaDir string
	mounter  MediaMounter
	mounted  *mountedMedia

	shutdown *shutdown

	now func() time.Time
}

// Option customizes the Redfish server.
type Option func(*redfishServer)

// WithHTTPClient sets the HTTP client used to download virtual media images.
func WithHTTPClient(client *http.Client) Option {
	return func(s *redfishServer) {
		if client != nil {
			s.httpClient = client
		}
	}
}

// WithEventSource sets the Incus event stream, which must not be the client used for requests, watched in the background until the context of WithContext is done.
// The source must be scoped to the same Incus project as the request client.
func WithEventSource(source EventSource) Option {
	return func(s *redfishServer) {
		s.events = source
	}
}

// WithContext sets the context that aborts the server. Its end stops the event watcher and the background work.
// It also unmounts streamed media. The device stays, so the next start mounts the media again.
// A Service.Close after the abort still removes the streamed media device.
func WithContext(ctx context.Context) Option {
	return func(s *redfishServer) {
		if ctx != nil {
			s.ctx = ctx
		}
	}
}

// WithProfile sets the profile describing the behavior of the server, defaults to the generic profile.
func WithProfile(p profile.Profile) Option {
	return func(s *redfishServer) {
		s.profile = p
	}
}

// WithClock sets the clock of the server, defaults to time.Now.
func WithClock(now func() time.Time) Option {
	return func(s *redfishServer) {
		if now != nil {
			s.now = now
		}
	}
}

var _ ServerInterface = (*redfishServer)(nil)

func NewRedfishServer(instanceName string, client IncusClient, opts ...Option) *redfishServer {
	s := &redfishServer{
		instanceName: instanceName,
		client:       transientRetryClient{IncusClient: client, sleep: time.Sleep},
		httpClient:   http.DefaultClient,
		ctx:          context.Background(),
		resets:       &resetTracker{instanceName: instanceName},
		eventLog:     &systemEventLog{instanceName: instanceName},
		busyReads:    &busyCounter{},

		databaseRefresh: &databaseRefresh{},

		unreachableWindow: &unreachableWindow{},
		keyResetView:      &keyResetView{},
		tasks:             &taskRegistry{},
		profile:           profile.Default(),
		powerMu:           &sync.Mutex{},
		mediaMu:           &sync.Mutex{},
		resetMu:           &sync.Mutex{},
		mounted:           &mountedMedia{},
		shutdown:          newShutdown(),
		now:               time.Now,
	}

	for _, opt := range opts {
		opt(s)
	}

	// Canceling the outer context aborts. Close never cancels the outer one. It cancels the inner one to stop the background work and the watcher.
	outer := s.ctx
	s.ctx, s.shutdown.cancel = context.WithCancel(outer)
	s.shutdown.hold, s.shutdown.release = context.WithCancel(s.ctx)

	s.bios = biosStore{bios: s.profile.BIOS}

	if s.mounter == nil {
		s.mounter = fuseMounter{dir: s.mediaDir, client: s.httpClient}
	}

	if s.profile.VirtualMedia.Delivery != profile.DeliveryFullFetch {
		s.restoreMedia()

		aborted := make(chan struct{})
		stop := context.AfterFunc(outer, func() {
			defer close(aborted)

			err := s.mounted.release()
			if err != nil {
				log.Printf("remove the media of instance %q: %v", s.instanceName, err)
			}
		})

		s.shutdown.stopAbort = func() {
			if !stop() {
				<-aborted
			}
		}
	}

	s.resets.observers = append(s.resets.observers, s.databaseRefresh.poweredOn)
	s.resets.lifecycleObservers = append(s.resets.lifecycleObservers, s.eventLog.record)
	s.eventLog.watched = s.events != nil

	if s.profile.BIOS.Pending {
		s.resets.onPowerOn(s.applyPendingOnPowerOn)
	}

	if s.profile.VirtualMedia.BootOverrideOnce {
		s.resets.onPowerOn(func(_ context.Context, event powerEvent) error { return s.consumeBootOnce(event.At) })
	}

	if s.events != nil {
		s.shutdown.watcher.Go(func() { s.resets.watch(s.ctx, s.events) })
	}

	return s
}

func validateManagerID(w http.ResponseWriter, managerID string) bool {
	if managerID != managerName {
		responseErr(w, http.StatusNotFound)
		return false
	}

	return true
}

type mediaSlot struct {
	// collection is the path of the VirtualMedia collection.
	collection string
	id         string
}

func (m mediaSlot) path() string {
	return m.collection + "/" + m.id
}

func (s redfishServer) managerMediaCollection() string {
	return fmt.Sprintf("/redfish/v1/Managers/%s/VirtualMedia", managerName)
}

func (s redfishServer) systemMediaCollection() string {
	return fmt.Sprintf("/redfish/v1/Systems/%s/VirtualMedia", s.instanceName)
}

func (s redfishServer) firstMediaSlot() mediaSlot {
	collection := s.managerMediaCollection()
	if s.profile.VirtualMedia.Locations[0] == profile.MediaLocationSystems {
		collection = s.systemMediaCollection()
	}

	return mediaSlot{collection: collection, id: s.profile.VirtualMedia.ID}
}

func (s redfishServer) managerMedia(w http.ResponseWriter, managerID string, virtualMediaID string) (mediaSlot, bool) {
	if !validateManagerID(w, managerID) {
		return mediaSlot{}, false
	}

	if !s.profile.VirtualMedia.HasLocation(profile.MediaLocationManagers) || virtualMediaID != s.profile.VirtualMedia.ID {
		responseErr(w, http.StatusNotFound)
		return mediaSlot{}, false
	}

	return mediaSlot{collection: s.managerMediaCollection(), id: virtualMediaID}, true
}

func (s redfishServer) systemMedia(w http.ResponseWriter, systemID string, virtualMediaID string) (mediaSlot, bool) {
	if !s.validateComputerSystemID(w, systemID) {
		return mediaSlot{}, false
	}

	if !s.profile.VirtualMedia.HasLocation(profile.MediaLocationSystems) || virtualMediaID != s.profile.VirtualMedia.ID {
		responseErr(w, http.StatusNotFound)
		return mediaSlot{}, false
	}

	return mediaSlot{collection: s.systemMediaCollection(), id: virtualMediaID}, true
}

func (s redfishServer) validateComputerSystemID(w http.ResponseWriter, computerSystemID string) bool {
	if computerSystemID != s.instanceName {
		responseErr(w, http.StatusNotFound)
		return false
	}

	return true
}

func (s redfishServer) validateDatabaseID(w http.ResponseWriter, computerSystemID string, databaseID string) (secureBootDatabase, bool) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return secureBootDatabase{}, false
	}

	db, ok := lookupSecureBootDatabase(databaseID)
	if !ok {
		responseErr(w, http.StatusNotFound)
		return secureBootDatabase{}, false
	}

	return db, true
}

func (s redfishServer) hasNVRAMSupport(w http.ResponseWriter) bool {
	if !s.client.HasExtension(nvramExtension) {
		responseErrWithMessage(w, http.StatusNotImplemented, fmt.Sprintf("the Incus server is missing the %q API extension", nvramExtension))
		return false
	}

	return true
}

func (s redfishServer) GetRedfishV1(w http.ResponseWriter, r *http.Request) {
	// The generated route is a subtree pattern, which also matches every unknown path.
	if r.URL.Path != "/redfish/v1/" {
		responseErr(w, http.StatusNotFound)
		return
	}

	response(w, ServiceRootV1220ServiceRoot{
		OdataID:   ref("/redfish/v1/"),
		OdataType: ref("#ServiceRoot.v1_22_0.ServiceRoot"),
		// EventService: &OdataV4IdRef{
		// 	OdataID: ref("/redfish/v1/EventService"),
		// },
		ID: "RootService",
		// Links: ServiceRootV1220Links{
		// 	Sessions: OdataV4IdRef{
		// 		OdataID: ref("/redfish/v1/SessionService/Sessions"),
		// 	},
		// },
		Managers: &OdataV4IdRef{
			OdataID: ref("/redfish/v1/Managers"),
		},
		Name:           "Root Service",
		RedfishVersion: ref("1.21.0"),
		Registries:     &OdataV4IdRef{OdataID: ref(registriesPath)},
		Tasks:          s.tasksLink(),
		// SessionService: &OdataV4IdRef{
		// 	OdataID: ref("/redfish/v1/SessionService"),
		// },
		Systems: &OdataV4IdRef{
			OdataID: ref("/redfish/v1/Systems"),
		},
	})
}

const managerName = "bmc1"

func (s redfishServer) GetRedfishV1Managers(w http.ResponseWriter, r *http.Request) {
	response(w, ManagerCollectionManagerCollection{
		OdataID:   ref("/redfish/v1/Managers"),
		OdataType: ref("#ManagerCollection.ManagerCollection"),
		Members: &[]OdataV4IdRef{
			{
				OdataID: ref(fmt.Sprintf("/redfish/v1/Managers/%s", managerName)),
			},
		},
		MembersOdataCount: ref(OdataV4Count(1)),
		Name:              "Manager Collection",
	})
}

func (s redfishServer) GetRedfishV1ManagersManagerID(w http.ResponseWriter, r *http.Request, managerID string) {
	if !validateManagerID(w, managerID) {
		return
	}

	var virtualMedia *OdataV4IdRef
	if s.profile.VirtualMedia.HasLocation(profile.MediaLocationManagers) {
		virtualMedia = &OdataV4IdRef{OdataID: ref(s.managerMediaCollection())}
	}

	response(w, ManagerV1250Manager{
		OdataID:      ref(fmt.Sprintf("/redfish/v1/Managers/%s", managerName)),
		OdataType:    ref("#Manager.v1_25_0.Manager"),
		VirtualMedia: virtualMedia,
		ID:           managerName,
		Links: &ManagerV1250Links{
			ManagerForServers: &[]OdataV4IdRef{
				{
					OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s", s.instanceName)),
				},
			},
			ManagerForServersOdataCount: ref(OdataV4Count(1)),
		},
		Name: managerName,
	})
}

func (s redfishServer) PatchRedfishV1ManagersManagerID(w http.ResponseWriter, r *http.Request, managerID string) {
	if !validateManagerID(w, managerID) {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) PutRedfishV1ManagersManagerID(w http.ResponseWriter, r *http.Request, managerID string) {
	if !validateManagerID(w, managerID) {
		return
	}

	responseNotImplemented(w)
}

const (
	bootMediaDeviceName = "boot-media"
	bootMediaImageKey   = redfishConfigPrefix + "image"
)

func (s redfishServer) GetRedfishV1ManagersManagerIDVirtualMedia(w http.ResponseWriter, r *http.Request, managerID string) {
	if !validateManagerID(w, managerID) {
		return
	}

	if !s.profile.VirtualMedia.HasLocation(profile.MediaLocationManagers) {
		responseErr(w, http.StatusNotFound)
		return
	}

	s.getVirtualMediaCollection(w, s.managerMediaCollection())
}

func (s redfishServer) getVirtualMediaCollection(w http.ResponseWriter, collection string) {
	response(w, VirtualMediaCollectionVirtualMediaCollection{
		OdataID:   ref(collection),
		OdataType: ref("#VirtualMediaCollection.VirtualMediaCollection"),
		Members: &[]OdataV4IdRef{
			{
				OdataID: ref(collection + "/" + s.profile.VirtualMedia.ID),
			},
		},
		MembersOdataCount: ref(OdataV4Count(1)),
		Name:              "Virtual Media Collection",
	})
}

func (s redfishServer) GetRedfishV1ManagersManagerIDVirtualMediaVirtualMediaID(w http.ResponseWriter, r *http.Request, managerID string, virtualMediaID string) {
	slot, ok := s.managerMedia(w, managerID, virtualMediaID)
	if !ok {
		return
	}

	s.getVirtualMedia(w, slot)
}

func (s redfishServer) getVirtualMedia(w http.ResponseWriter, slot mediaSlot) {
	instance, _, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	device, inserted := instance.Devices[bootMediaDeviceName]

	var image *string

	imageURL := device[bootMediaImageKey]
	if inserted && imageURL != "" {
		image = ref(imageURL)
	}

	connectedViaURI := VirtualMediaV170VirtualMedia_ConnectedVia{}
	_ = connectedViaURI.FromVirtualMediaV170ConnectedVia(VirtualMediaV170ConnectedViaURI)

	transferMethod, transferProtocol := transferOfMedia(device, image)

	base := slot.path()

	response(w, virtualMediaGetResponse{
		VirtualMediaV170VirtualMedia: VirtualMediaV170VirtualMedia{
			OdataID:              ref(base),
			OdataType:            ref("#VirtualMedia.v1_7_0.VirtualMedia"),
			ID:                   slot.id,
			Name:                 slot.id,
			MediaTypes:           s.virtualMediaTypes(),
			Image:                image,
			TransferMethod:       transferMethod,
			TransferProtocolType: transferProtocol,
			ConnectedVia:         ref(connectedViaURI),
			Inserted:             ref(inserted),
			WriteProtected:       ref(true),
			VerifyCertificate:    ref(false),
		},
		Actions: s.virtualMediaActions(base),
	})
}

func (s redfishServer) virtualMediaTypes() *[]VirtualMediaV170MediaType {
	mediaTypes := make([]VirtualMediaV170MediaType, 0, len(s.profile.VirtualMedia.MediaTypes))
	for _, mediaType := range s.profile.VirtualMedia.MediaTypes {
		mediaTypes = append(mediaTypes, VirtualMediaV170MediaType(mediaType))
	}

	return &mediaTypes
}

func transferOfMedia(device map[string]string, image *string) (*VirtualMediaV170VirtualMedia_TransferMethod, *VirtualMediaV170VirtualMedia_TransferProtocolType) {
	// Like on real BMCs, only an inserted image has a transfer method and protocol.
	// A full fetch has no transfer method, like on HPE iLO.
	if image == nil {
		return nil, nil
	}

	var method *VirtualMediaV170VirtualMedia_TransferMethod

	delivery := profile.Delivery(device[bootMediaDeliveryKey])
	if delivery == profile.DeliveryStream || delivery == profile.DeliveryPrefetch {
		method = &VirtualMediaV170VirtualMedia_TransferMethod{}
		_ = method.FromVirtualMediaV170TransferMethod(Stream)
	}

	var protocol *VirtualMediaV170VirtualMedia_TransferProtocolType

	u, err := url.Parse(*image)
	if err == nil {
		switch strings.ToUpper(u.Scheme) {
		case string(HTTP):
			protocol = &VirtualMediaV170VirtualMedia_TransferProtocolType{}
			_ = protocol.FromVirtualMediaV170TransferProtocolType(HTTP)

		case string(HTTPS):
			protocol = &VirtualMediaV170VirtualMedia_TransferProtocolType{}
			_ = protocol.FromVirtualMediaV170TransferProtocolType(HTTPS)
		}
	}

	return method, protocol
}

func (s redfishServer) virtualMediaActions(base string) *virtualMediaActions {
	actions := &virtualMediaActions{
		HashVirtualMediaEjectMedia: virtualMediaActionTarget{
			Target: base + "/Actions/VirtualMedia.EjectMedia",
		},
	}

	switch s.profile.VirtualMedia.Insert {
	case profile.MediaInsertStandard:
		actions.HashVirtualMediaInsertMedia = &virtualMediaActionTarget{
			Target: base + "/Actions/VirtualMedia.InsertMedia",
		}

		if s.profile.VirtualMedia.ActionInfo {
			actions.HashVirtualMediaInsertMedia.ActionInfo = base + "/InsertMediaActionInfo"
		}

	case profile.MediaInsertOEM:
		vendor := s.profile.VirtualMedia.OEMVendor
		actions.Oem = map[string]any{
			vendor: map[string]any{
				"#" + s.oemInsertAction(): virtualMediaActionTarget{Target: base + "/Actions/Oem/" + s.oemInsertAction()},
			},
		}
	}

	return actions
}

func (s redfishServer) oemInsertAction() string {
	return s.profile.VirtualMedia.OEMVendor + "VirtualMedia." + s.profile.VirtualMedia.OEMAction
}

func (s redfishServer) registerVirtualMediaRoutes(mux *http.ServeMux) {
	s.registerSystemMediaRoutes(mux)

	if s.profile.VirtualMedia.Insert != profile.MediaInsertOEM {
		return
	}

	mux.HandleFunc("POST /redfish/v1/Managers/{ManagerId}/VirtualMedia/{VirtualMediaId}/Actions/Oem/"+s.oemInsertAction(), func(w http.ResponseWriter, r *http.Request) {
		_, ok := s.managerMedia(w, r.PathValue("ManagerId"), r.PathValue("VirtualMediaId"))
		if ok {
			s.oemInsertMedia(w, r)
		}
	})

	mux.HandleFunc("POST /redfish/v1/Systems/{ComputerSystemId}/VirtualMedia/{VirtualMediaId}/Actions/Oem/"+s.oemInsertAction(), func(w http.ResponseWriter, r *http.Request) {
		_, ok := s.systemMedia(w, r.PathValue("ComputerSystemId"), r.PathValue("VirtualMediaId"))
		if ok {
			s.oemInsertMedia(w, r)
		}
	})
}

func (s redfishServer) registerSystemMediaRoutes(mux *http.ServeMux) {
	// The generated routes only cover the manager, so these routes call the same code.
	const base = "/redfish/v1/Systems/{ComputerSystemId}/VirtualMedia"

	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
		if !s.validateComputerSystemID(w, r.PathValue("ComputerSystemId")) {
			return
		}

		if !s.profile.VirtualMedia.HasLocation(profile.MediaLocationSystems) {
			responseErr(w, http.StatusNotFound)
			return
		}

		s.getVirtualMediaCollection(w, s.systemMediaCollection())
	})

	// slotHandler calls handle for a request to the device below the system.
	slotHandler := func(handle func(w http.ResponseWriter, r *http.Request, slot mediaSlot)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			slot, ok := s.systemMedia(w, r.PathValue("ComputerSystemId"), r.PathValue("VirtualMediaId"))
			if ok {
				handle(w, r, slot)
			}
		}
	}

	mux.HandleFunc("GET "+base+"/{VirtualMediaId}", slotHandler(func(w http.ResponseWriter, _ *http.Request, slot mediaSlot) {
		s.getVirtualMedia(w, slot)
	}))

	mux.HandleFunc("PATCH "+base+"/{VirtualMediaId}", slotHandler(s.patchVirtualMedia))

	mux.HandleFunc("POST "+base+"/{VirtualMediaId}/Actions/VirtualMedia.InsertMedia", slotHandler(func(w http.ResponseWriter, r *http.Request, _ mediaSlot) {
		s.insertMediaAction(w, r)
	}))

	mux.HandleFunc("POST "+base+"/{VirtualMediaId}/Actions/VirtualMedia.EjectMedia", slotHandler(func(w http.ResponseWriter, _ *http.Request, _ mediaSlot) {
		s.ejectMediaAction(w)
	}))

	mux.HandleFunc("GET "+base+"/{VirtualMediaId}/InsertMediaActionInfo", slotHandler(func(w http.ResponseWriter, _ *http.Request, slot mediaSlot) {
		s.insertMediaActionInfo(w, slot)
	}))
}

func (s redfishServer) oemInsertMedia(w http.ResponseWriter, r *http.Request) {
	// OEM actions predate the other parameters of the standard action, so only the image counts.
	request := struct {
		Image string `json:"Image"`
	}{}

	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	if request.Image == "" {
		responseErrWithMessage(w, http.StatusBadRequest, "virtual media image is required")
		return
	}

	s.insertAndRespond(w, r, request.Image, "")
}

func (s redfishServer) insertAndRespond(w http.ResponseWriter, r *http.Request, image string, requestedType string) {
	mediaType, err := s.insertMediaType(requestedType, image)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	if !s.lockMedia(w) {
		return
	}

	if s.profile.VirtualMedia.InsertResponse != profile.InsertResponseTask {
		defer s.mediaMu.Unlock()

		err := s.insertVirtualMedia(r.Context(), image, mediaType)
		if err != nil {
			respondStatusError(w, err)
			return
		}

		responseDone(w, s.profile.VirtualMedia.InsertResponse, successMessage())

		return
	}

	taskID := s.tasks.create(s.firstMediaSlot().path(), TaskV174TaskStateRunning)

	// The insert outlives the request, so it stops with the server context.
	admitted := s.goBackground(func() {
		defer s.mediaMu.Unlock()

		err := s.insertVirtualMedia(s.ctx, image, mediaType)
		if err != nil {
			s.tasks.fail(taskID, errorMessages(err)...)
			return
		}

		s.tasks.complete(taskID)
	})
	if !admitted {
		s.mediaMu.Unlock()
		s.tasks.fail(taskID, errorMessages(errShuttingDown)...)
		s.respondShuttingDown(w, "insert")

		return
	}

	responseAccepted(w, taskMonitorPath(taskID))
}

func (s redfishServer) lockMedia(w http.ResponseWriter) bool {
	if !s.mediaMu.TryLock() {
		responseErrWithMessage(w, http.StatusConflict, "virtual media is being inserted or ejected")
		return false
	}

	return true
}

// virtualMediaGetResponse overrides the Actions field of the generated
// VirtualMediaV170VirtualMedia type.
type virtualMediaGetResponse struct {
	VirtualMediaV170VirtualMedia
	Actions *virtualMediaActions `json:"Actions,omitempty"`
}

type virtualMediaActionTarget struct {
	Target     string `json:"target"`
	ActionInfo string `json:"@Redfish.ActionInfo,omitempty"`
}

type virtualMediaActions struct {
	HashVirtualMediaEjectMedia  virtualMediaActionTarget  `json:"#VirtualMedia.EjectMedia"`
	HashVirtualMediaInsertMedia *virtualMediaActionTarget `json:"#VirtualMedia.InsertMedia,omitempty"`
	Oem                         map[string]any            `json:"Oem,omitempty"`
}

func (s redfishServer) PatchRedfishV1ManagersManagerIDVirtualMediaVirtualMediaID(w http.ResponseWriter, r *http.Request, managerID string, virtualMediaID string) {
	slot, ok := s.managerMedia(w, managerID, virtualMediaID)
	if !ok {
		return
	}

	s.patchVirtualMedia(w, r, slot)
}

func (s redfishServer) patchVirtualMedia(w http.ResponseWriter, r *http.Request, slot mediaSlot) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	request := VirtualMediaV170VirtualMedia{}
	err = json.NewDecoder(bytes.NewReader(body)).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	if request.Inserted == nil {
		responseErrWithMessage(w, http.StatusBadRequest, "virtual media inserted state is required")
		return
	}

	if *request.Inserted && request.Image == nil {
		responseErrWithMessage(w, http.StatusBadRequest, "virtual media image is required")
		return
	}

	if *request.Inserted && s.profile.VirtualMedia.Insert == profile.MediaInsertOEM {
		responseErrWithMessage(w, http.StatusBadRequest, "virtual media is only inserted through the OEM action")
		return
	}

	var mediaType profile.MediaType

	if *request.Inserted {
		mediaType, err = s.insertMediaType(requestedMediaType(body), deref(request.Image))
		if err != nil {
			respondStatusError(w, err)
			return
		}
	}

	if !s.lockMedia(w) {
		return
	}

	defer s.mediaMu.Unlock()

	if !*request.Inserted {
		err = s.ejectVirtualMedia()
	} else {
		err = s.insertVirtualMedia(r.Context(), deref(request.Image), mediaType)
	}

	if err != nil {
		respondStatusError(w, err)
		return
	}

	s.respondPatch(w, r, func(w http.ResponseWriter, _ *http.Request) {
		s.getVirtualMedia(w, slot)
	})
}

// statusError pairs an error with the HTTP status code the
// response to the client should use.
type statusError struct {
	status int
	err    error

	// messages become @Message.ExtendedInfo of the answer, if set.
	messages []redfishMessage

	// retryAfter becomes the Retry-After header of the answer, if set.
	retryAfter time.Duration
}

func (e *statusError) Error() string {
	return e.err.Error()
}

func (e *statusError) Unwrap() error {
	return e.err
}

func statusErrorf(status int, format string, args ...any) error {
	return &statusError{status: status, err: fmt.Errorf(format, args...)}
}

// respondStatusError writes the response for a status error:
// the status code it carries, or 500 for any other error.
func respondStatusError(w http.ResponseWriter, err error) {
	var statusErr *statusError
	if errors.As(err, &statusErr) {
		if statusErr.retryAfter > 0 {
			w.Header().Set("Retry-After", retryAfterSeconds(statusErr.retryAfter))
		}

		responseRedfishError(w, statusErr.status, statusErr.Error(), statusErr.messages...)
		return
	}

	responseRedfishError(w, http.StatusInternalServerError, err.Error(), redfishMessage{MessageID: "Base.1.18.InternalError", Message: err.Error()})
}

// respondLogError keeps a 403 of Incus. Redfish clients can then tell missing permissions from a failure.
func respondLogError(w http.ResponseWriter, err error) {
	status, ok := incusapi.StatusErrorMatch(err, http.StatusForbidden)
	if !ok {
		respondStatusError(w, err)
		return
	}

	responseErrWithMessage(w, status, err.Error())
}

func (s redfishServer) ejectVirtualMedia() error {
	instance, etag, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		return err
	}

	_, inserted := instance.Devices["boot-media"]
	if !inserted {
		return statusErrorf(http.StatusConflict, "no virtual media is inserted")
	}

	originalDevice := cloneStringMap(instance.Devices["boot-media"])
	delete(instance.Devices, "boot-media")

	op, err := s.client.UpdateInstance(s.instanceName, instance.Writable(), etag)
	if err != nil {
		return err
	}

	err = op.Wait()
	if err != nil {
		return err
	}

	// A streamed or downloaded image has no volume, its file goes away with the mount.
	// The known path also covers a restart of the proxy since the insert.
	// The source of the device is never trusted, any user of Incus can change it.
	delivery := profile.Delivery(originalDevice[bootMediaDeliveryKey])
	if delivery != "" {
		err = s.mounted.close()
		if delivery == profile.DeliveryFullFetch && s.mediaDir != "" {
			err = errors.Join(err, downloadedMedia{path: filepath.Join(s.mediaDir, downloadedMediaName)}.Close())
		}

		if err != nil {
			log.Printf("remove the media of instance %q: %v", s.instanceName, err)
		}

		return nil
	}

	err = s.client.DeleteStoragePoolVolume("default", "custom", fmt.Sprintf("%s-boot-media.iso", s.instanceName))
	if err != nil {
		rollbackErr := s.restoreBootMediaDevice(originalDevice)
		return combineRollbackError(err, rollbackErr)
	}

	return nil
}

func (s redfishServer) insertVirtualMedia(ctx context.Context, image string, mediaType profile.MediaType) error {
	instance, etag, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		return err
	}

	_, inserted := instance.Devices["boot-media"]
	if inserted {
		return statusErrorf(http.StatusConflict, "virtual media is already inserted")
	}

	// An eject outside of the proxy leaves the mount behind. The next mount uses the same mount point.
	err = s.mounted.close()
	if err != nil {
		return fmt.Errorf("remove the previous media: %w", err)
	}

	mounted, err := s.mountMedia(ctx, image, mediaType)
	if err != nil {
		return err
	}

	if mounted != nil {
		return s.attachMountedMedia(instance, etag, image, mediaType, s.profile.VirtualMedia.Delivery, mounted)
	}

	if !mediaType.IsOptical() {
		downloaded, err := s.downloadMedia(ctx, image)
		if err != nil {
			return err
		}

		return s.attachMountedMedia(instance, etag, image, mediaType, profile.DeliveryFullFetch, downloaded)
	}

	body, err := s.fetchImage(ctx, image)
	if err != nil {
		return err
	}

	defer func() {
		_ = body.Close()
	}()

	op, err := s.client.CreateStoragePoolVolumeFromISO("default", incusclient.StorageVolumeBackupArgs{
		Name:       fmt.Sprintf("%s-boot-media.iso", s.instanceName),
		BackupFile: body,
	})
	if err != nil {
		return err
	}

	err = op.Wait()
	if err != nil {
		rollbackErr := s.deleteBootMediaVolume()
		return combineRollbackError(err, rollbackErr)
	}

	instance.Devices[bootMediaDeviceName] = map[string]string{
		"pool":            "default",
		"source":          fmt.Sprintf("%s-boot-media.iso", s.instanceName),
		"type":            "disk",
		bootMediaImageKey: image,
	}

	op, err = s.client.UpdateInstance(s.instanceName, instance.Writable(), etag)
	if err != nil {
		rollbackErr := s.deleteBootMediaVolume()
		return combineRollbackError(err, rollbackErr)
	}

	err = op.Wait()
	if err != nil {
		rollbackErr := s.deleteBootMediaVolume()
		return combineRollbackError(err, rollbackErr)
	}

	return nil
}

const bootOnceKey = redfishConfigPrefix + "boot.once"

func bootOverride(instance *incusapi.Instance) ComputerSystemV1290BootSourceOverrideEnabled {
	if instance.Devices["boot-media"]["boot.priority"] == "" {
		return ComputerSystemV1290BootSourceOverrideEnabledDisabled
	}

	_, once := instance.Config[bootOnceKey]
	if once {
		return ComputerSystemV1290BootSourceOverrideEnabledOnce
	}

	return ComputerSystemV1290BootSourceOverrideEnabledContinuous
}

func (s redfishServer) setBootOverride(enabled ComputerSystemV1290BootSourceOverrideEnabled) error {
	return s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		if bootOverride(instance) == enabled {
			return false, nil
		}

		device, inserted := put.Devices["boot-media"]
		if !inserted {
			return false, statusErrorf(http.StatusConflict, "no virtual media is inserted")
		}

		if put.Config == nil {
			put.Config = map[string]string{}
		}

		device = cloneStringMap(device)
		delete(device, "boot.priority")
		delete(put.Config, bootOnceKey)

		switch enabled {
		case ComputerSystemV1290BootSourceOverrideEnabledOnce:
			device["boot.priority"] = "10"
			put.Config[bootOnceKey] = s.now().UTC().Format(time.RFC3339Nano)

		case ComputerSystemV1290BootSourceOverrideEnabledContinuous:
			device["boot.priority"] = "10"
		}

		put.Devices["boot-media"] = device

		return true, nil
	})
}

func (s redfishServer) consumeBootOnce(poweredOn time.Time) error {
	// QEMU keeps the boot order of the running VM, but the config change makes the next guest reboot a full restart, which no longer boots the media.
	// Incus runs each event handler in its own goroutine, so a late event must not drop an override for the next power on.
	return s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		marker, once := put.Config[bootOnceKey]
		if !once {
			return false, nil
		}

		// A marker without a valid time is older than any power on.
		setAt, err := time.Parse(time.RFC3339Nano, marker)
		if err == nil && !setAt.Before(poweredOn) {
			return false, nil
		}

		delete(put.Config, bootOnceKey)

		device, inserted := put.Devices["boot-media"]
		if inserted {
			device = cloneStringMap(device)
			delete(device, "boot.priority")
			put.Devices["boot-media"] = device
		}

		return true, nil
	})
}

func (s redfishServer) PutRedfishV1ManagersManagerIDVirtualMediaVirtualMediaID(w http.ResponseWriter, r *http.Request, managerID string, virtualMediaID string) {
	_, ok := s.managerMedia(w, managerID, virtualMediaID)
	if !ok {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) PostRedfishV1ManagersManagerIDVirtualMediaVirtualMediaIDActionsVirtualMediaEjectMedia(w http.ResponseWriter, r *http.Request, managerID string, virtualMediaID string) {
	_, ok := s.managerMedia(w, managerID, virtualMediaID)
	if !ok {
		return
	}

	s.ejectMediaAction(w)
}

func (s redfishServer) ejectMediaAction(w http.ResponseWriter) {
	if !s.lockMedia(w) {
		return
	}

	defer s.mediaMu.Unlock()

	err := s.ejectVirtualMedia()
	if err != nil {
		respondStatusError(w, err)
		return
	}

	responseDone(w, s.profile.VirtualMedia.InsertResponse, successMessage())
}

func (s redfishServer) PostRedfishV1ManagersManagerIDVirtualMediaVirtualMediaIDActionsVirtualMediaInsertMedia(w http.ResponseWriter, r *http.Request, managerID string, virtualMediaID string) {
	_, ok := s.managerMedia(w, managerID, virtualMediaID)
	if !ok {
		return
	}

	s.insertMediaAction(w, r)
}

func (s redfishServer) insertMediaAction(w http.ResponseWriter, r *http.Request) {
	// The route is generated, so it answers like an absent one for the other variants.
	if s.profile.VirtualMedia.Insert != profile.MediaInsertStandard {
		responseErr(w, http.StatusNotFound)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	request := VirtualMediaV170InsertMediaRequestBody{}
	err = json.NewDecoder(bytes.NewReader(body)).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	if s.refuseInsertParameters(w, body) {
		return
	}

	if request.Image == "" {
		responseErrWithMessage(w, http.StatusBadRequest, "virtual media image is required")
		return
	}

	if request.TransferProtocolType != nil && *request.TransferProtocolType != HTTP && *request.TransferProtocolType != HTTPS {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("transfer protocol %s is not supported, only HTTP and HTTPS are supported", *request.TransferProtocolType))
		return
	}

	s.insertAndRespond(w, r, request.Image, requestedMediaType(body))
}

func requestedMediaType(body []byte) string {
	var request struct {
		MediaType string `json:"MediaType"`
	}

	_ = json.Unmarshal(body, &request)

	return request.MediaType
}

var diskImageExtensions = []string{".img", ".raw", ".bin"} // A real BMC attaches images with these extensions as a USB stick.

func (s redfishServer) insertMediaType(requested string, image string) (profile.MediaType, error) {
	// A requested media type must be offered. Without one, the extension of the image decides, like on a real BMC.
	media := s.profile.VirtualMedia

	if requested != "" {
		mediaType := profile.MediaType(requested)
		if !media.HasMediaType(mediaType) {
			return "", statusErrorf(http.StatusBadRequest, "media type %q is not supported, the device supports %s", requested, joinMediaTypes(media.MediaTypes))
		}

		return mediaType, nil
	}

	extension := ""

	u, err := url.Parse(image)
	if err == nil {
		extension = strings.ToLower(path.Ext(u.Path))
	}

	diskImage := slices.Contains(diskImageExtensions, extension)

	for _, mediaType := range media.MediaTypes {
		if mediaType.IsOptical() != diskImage {
			return mediaType, nil
		}
	}

	return media.MediaTypes[0], nil
}

func joinMediaTypes(mediaTypes []profile.MediaType) string {
	names := make([]string, 0, len(mediaTypes))
	for _, mediaType := range mediaTypes {
		names = append(names, string(mediaType))
	}

	return strings.Join(names, ", ")
}

func (s redfishServer) refuseInsertParameters(w http.ResponseWriter, body []byte) bool {
	// Name the parameter in the message, the arguments and the related properties, like iDRAC, so a client knows what to drop.
	refused := s.profile.VirtualMedia.RefusedParameters
	if len(refused.Names) == 0 {
		return false
	}

	var request map[string]json.RawMessage

	err := json.Unmarshal(body, &request)
	if err != nil {
		return false
	}

	for _, name := range refused.Names {
		_, ok := request[name]
		if !ok {
			continue
		}

		message := fmt.Sprintf("The action InsertMedia was submitted with the invalid parameter %s.", name)
		responseRedfishError(w, refused.Error.Status, message, redfishMessage{
			MessageID:         refused.Error.MessageID,
			Message:           message,
			MessageArgs:       []string{"InsertMedia", name},
			RelatedProperties: []string{"#/" + name},
		})

		return true
	}

	return false
}

// actionInfo and actionInfoParameter mirror the Redfish ActionInfo schema
// (http://redfish.dmtf.org/schemas/v1/ActionInfo.v1_5_0.json). They are
// hand-written rather than generated because ActionInfo resources have
// service-defined URIs that the DMTF Redfish OpenAPI schema does not
// enumerate, so oapi-codegen never sees a path to generate types or a route
// for.
type actionInfo struct {
	OdataID    string                `json:"@odata.id"`
	OdataType  string                `json:"@odata.type"`
	ID         string                `json:"Id"`
	Name       string                `json:"Name"`
	Parameters []actionInfoParameter `json:"Parameters"`
}

type actionInfoParameter struct {
	Name            string   `json:"Name"`
	Required        bool     `json:"Required"`
	DataType        string   `json:"DataType,omitempty"`
	AllowableValues []string `json:"AllowableValues,omitempty"`
}

// GetRedfishV1ManagersManagerIDVirtualMediaVirtualMediaIDInsertMediaActionInfo
// serves the ActionInfo resource referenced by the InsertMedia action's
// "@Redfish.ActionInfo" annotation. It is not part of the generated
// ServerInterface, NewHandler registers it directly.
func (s redfishServer) GetRedfishV1ManagersManagerIDVirtualMediaVirtualMediaIDInsertMediaActionInfo(w http.ResponseWriter, r *http.Request, managerID string, virtualMediaID string) {
	slot, ok := s.managerMedia(w, managerID, virtualMediaID)
	if !ok {
		return
	}

	s.insertMediaActionInfo(w, slot)
}

func (s redfishServer) insertMediaActionInfo(w http.ResponseWriter, slot mediaSlot) {
	if s.profile.VirtualMedia.Insert != profile.MediaInsertStandard || !s.profile.VirtualMedia.ActionInfo {
		responseErr(w, http.StatusNotFound)
		return
	}

	response(w, actionInfo{
		OdataID:   slot.path() + "/InsertMediaActionInfo",
		OdataType: "#ActionInfo.v1_5_0.ActionInfo",
		ID:        "InsertMediaActionInfo",
		Name:      "Insert Media Action Info",
		// A refused parameter is unknown to the BMC, so it does not publish it.
		Parameters: slices.DeleteFunc([]actionInfoParameter{
			{Name: "Image", Required: true, DataType: "String"},
			{Name: "TransferProtocolType", Required: false, DataType: "String", AllowableValues: []string{string(HTTP), string(HTTPS)}},
			{Name: "Inserted", Required: false, DataType: "Boolean"},
			{Name: "WriteProtected", Required: false, DataType: "Boolean"},
		}, func(p actionInfoParameter) bool {
			return slices.Contains(s.profile.VirtualMedia.RefusedParameters.Names, p.Name)
		}),
	})
}

// instanceConfig returns the effective configuration of the instance,
// preferring the expanded configuration so that keys coming from a profile are
// taken into account.
func instanceConfig(instance *incusapi.Instance) map[string]string {
	if len(instance.ExpandedConfig) > 0 {
		return instance.ExpandedConfig
	}

	return instance.Config
}

// instanceDevices returns the effective devices of the instance, preferring
// the expanded devices so that devices coming from a profile are taken into
// account.
func instanceDevices(instance *incusapi.Instance) incusapi.DevicesMap {
	if len(instance.ExpandedDevices) > 0 {
		return instance.ExpandedDevices
	}

	return instance.Devices
}

// instanceCPUCount returns the number of vCPUs configured for the instance,
// defaulting to one if limits.cpu is absent or is not a plain count.
func instanceCPUCount(instance *incusapi.Instance) int64 {
	cfgLimitCPU, ok := instanceConfig(instance)["limits.cpu"]
	if !ok {
		return 1
	}

	cpuNo, err := strconv.ParseInt(cfgLimitCPU, 10, 64)
	if err != nil {
		return 1
	}

	return cpuNo
}

// instanceUUID returns the SMBIOS UUID of the instance, or nil if it has none yet.
func instanceUUID(instance *incusapi.Instance) *ComputerSystemV1290ComputerSystem_UUID {
	cfgUUID := instanceConfig(instance)["volatile.uuid"]
	if cfgUUID == "" {
		return nil
	}

	systemUUID := ComputerSystemV1290ComputerSystem_UUID{}
	_ = systemUUID.FromResourceUUID(cfgUUID)

	return &systemUUID
}

// instanceHasTPM reports whether the instance has a TPM device attached.
func instanceHasTPM(instance *incusapi.Instance) bool {
	for _, deviceConfig := range instanceDevices(instance) {
		if deviceConfig["type"] == "tpm" {
			return true
		}
	}

	return false
}

func cloneStringMap(source map[string]string) map[string]string {
	clone := make(map[string]string, len(source))
	for key, value := range source {
		clone[key] = value
	}

	return clone
}

func (s redfishServer) deleteBootMediaVolume() error {
	return s.client.DeleteStoragePoolVolume("default", "custom", fmt.Sprintf("%s-boot-media.iso", s.instanceName))
}

func (s redfishServer) restoreBootMediaDevice(device map[string]string) error {
	instance, etag, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		return err
	}

	if instance.Devices == nil {
		instance.Devices = incusapi.DevicesMap{}
	}

	instance.Devices["boot-media"] = cloneStringMap(device)

	op, err := s.client.UpdateInstance(s.instanceName, instance.Writable(), etag)
	if err != nil {
		return err
	}

	return op.Wait()
}

// combineRollbackError joins operationErr with rollbackErr, if the rollback
// itself also failed, so the caller's error response reports both.
func combineRollbackError(operationErr error, rollbackErr error) error {
	if rollbackErr != nil {
		return errors.Join(operationErr, fmt.Errorf("rollback failed: %w", rollbackErr))
	}

	return operationErr
}

func (s redfishServer) GetRedfishV1Systems(w http.ResponseWriter, r *http.Request) {
	response(w, ComputerSystemCollectionComputerSystemCollection{
		OdataID:   ref("/redfish/v1/Systems"),
		OdataType: ref("#ComputerSystemCollection.ComputerSystemCollection"),
		Members: &[]OdataV4IdRef{
			{
				OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s", s.instanceName)),
			},
		},
		MembersOdataCount: ref(OdataV4Count(1)),
		Name:              "Computer System Collection",
	})
}

func (s redfishServer) PostRedfishV1Systems(w http.ResponseWriter, r *http.Request) {
	responseNotImplemented(w)
}

func (s redfishServer) DeleteRedfishV1SystemsComputerSystemID(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemID(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	instance, _, err := s.client.GetInstance(computerSystemID)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	powerState := ComputerSystemV1290ComputerSystem_PowerState{}
	switch instance.Status {
	case "Running":
		_ = powerState.FromResourcePowerState(On)

	case "Stopped":
		fallthrough

	default:
		_ = powerState.FromResourcePowerState(Off)
	}

	lastResetTime, err := s.lastResetTime(instance)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	server, _, err := s.client.GetServer()
	if err != nil {
		respondStatusError(w, err)
		return
	}

	cpuNo := instanceCPUCount(instance)

	var trustedModules *[]ComputerSystemV1290TrustedModules

	if instanceHasTPM(instance) {
		interfaceType := ComputerSystemV1290TrustedModules_InterfaceType{}
		_ = interfaceType.FromComputerSystemV1290InterfaceType(TPM20)

		state := ResourceStatus_State{}
		_ = state.FromResourceState(ResourceStateEnabled)

		trustedModules = &[]ComputerSystemV1290TrustedModules{
			{
				InterfaceType: &interfaceType,
				Status:        &ResourceStatus{State: &state},
			},
		}
	}

	boot := systemBoot{
		BootSourceOverrideEnabled:                bootOverride(instance),
		BootSourceOverrideEnabledAllowableValues: s.bootSourceOverrideEnabledValues(),
		BootSourceOverrideTarget:                 ComputerSystemBootSourceNone,
		BootSourceOverrideTargetAllowableValues:  s.bootSourceOverrideTargetValues(),
	}

	if boot.BootSourceOverrideEnabled != ComputerSystemV1290BootSourceOverrideEnabledDisabled {
		boot.BootSourceOverrideTarget = bootSourceOfMedia(deviceMediaType(instance.Devices[bootMediaDeviceName]))
	}

	actions := &computerSystemActions{
		Reset: resetAction{
			Target:          fmt.Sprintf("/redfish/v1/Systems/%s/Actions/ComputerSystem.Reset", s.instanceName),
			AllowableValues: s.profile.Power.ResetTypes,
		},
	}

	var systemVirtualMedia *OdataV4IdRef
	if s.profile.VirtualMedia.HasLocation(profile.MediaLocationSystems) {
		systemVirtualMedia = &OdataV4IdRef{OdataID: ref(s.systemMediaCollection())}
	}

	response(w, computerSystemGetResponse{Boot: boot, Actions: actions, ComputerSystemV1290ComputerSystem: ComputerSystemV1290ComputerSystem{
		OdataID:   ref(fmt.Sprintf("/redfish/v1/Systems/%s", s.instanceName)),
		OdataType: ref("#ComputerSystem.v1_29_0.ComputerSystem"),
		Bios: &OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/Bios", s.instanceName)),
		},
		// The Incus version is what determines the firmware the instance boots
		// with, so it stands in for the BIOS version.
		BiosVersion:  ref(server.Environment.ServerVersion),
		BootProgress: bootProgress(lastResetTime),
		Processors: &OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/Processors", s.instanceName)),
		},

		ID:            s.instanceName,
		LastResetTime: lastResetTime,
		Links: &ComputerSystemV1290Links{
			ManagedBy: &[]OdataV4IdRef{
				{
					OdataID: ref(fmt.Sprintf("/redfish/v1/Managers/%s", managerName)),
				},
			},
			ManagedByOdataCount: ref(OdataV4Count(1)),
		},
		LogServices:  &OdataV4IdRef{OdataID: ref(s.logServicesPath())},
		Manufacturer: ref("linuxcontainers.org"),
		// TODO: add memory summary
		// MemorySummary: &ComputerSystemV1290MemorySummary{},
		Model:      ref("Incus (" + s.profile.Name + ")"),
		Name:       s.instanceName,
		PowerState: &powerState,
		// Every vCPU is exposed as its own processor, so the number of vCPUs is
		// both the socket and the logical processor count.
		ProcessorSummary: &ComputerSystemV1290ProcessorSummary{
			Count:                 ref(cpuNo),
			CoreCount:             ref(cpuNo),
			LogicalProcessorCount: ref(cpuNo),
		},
		SecureBoot: &OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot", s.instanceName)),
		},
		SerialNumber:   ref(s.instanceName),
		TrustedModules: trustedModules,
		UUID:           instanceUUID(instance),
		VirtualMedia:   systemVirtualMedia,
	}})
}

// lastResetTime returns when the instance last booted, nil if it is not running or the time is unknown.
func (s redfishServer) lastResetTime(instance *incusapi.Instance) (*time.Time, error) {
	if instance.Status != "Running" {
		return nil, nil
	}

	state, _, err := s.client.GetInstanceState(s.instanceName)
	if err != nil {
		return nil, err
	}

	// A guest reset handled in place by QEMU leaves StartedAt unchanged, so it only shows up as an event.
	resetTime := state.StartedAt

	restartedAt := s.resets.last()
	if restartedAt.After(resetTime) {
		resetTime = restartedAt
	}

	if resetTime.IsZero() {
		return nil, nil
	}

	return ref(resetTime.UTC()), nil
}

// bootProgress reports the boot started at the given time as handed over to the operating system.
func bootProgress(since *time.Time) *ComputerSystemV1290ComputerSystem_BootProgress {
	if since == nil {
		return nil
	}

	// The firmware phase of a VM is negligible and the guest does not report back.
	lastState := ComputerSystemV1290BootProgress_LastState{}
	_ = lastState.FromComputerSystemV1290BootProgressTypes(ComputerSystemV1290BootProgressTypesOSBootStarted)

	progress := ComputerSystemV1290ComputerSystem_BootProgress{}
	_ = progress.FromComputerSystemV1290BootProgress(ComputerSystemV1290BootProgress{
		LastState:     &lastState,
		LastStateTime: since,
	})

	return &progress
}

type computerSystemGetResponse struct {
	ComputerSystemV1290ComputerSystem
	Boot    systemBoot             `json:"Boot"`
	Actions *computerSystemActions `json:"Actions,omitempty"`
}

type computerSystemActions struct {
	Reset resetAction `json:"#ComputerSystem.Reset"`
}

type resetAction struct {
	Target          string              `json:"target"`
	AllowableValues []profile.ResetType `json:"ResetType@Redfish.AllowableValues,omitempty"`
}

type systemBoot struct {
	BootSourceOverrideEnabled                ComputerSystemV1290BootSourceOverrideEnabled   `json:"BootSourceOverrideEnabled"`
	BootSourceOverrideEnabledAllowableValues []ComputerSystemV1290BootSourceOverrideEnabled `json:"BootSourceOverrideEnabled@Redfish.AllowableValues"`
	BootSourceOverrideTarget                 ComputerSystemBootSource                       `json:"BootSourceOverrideTarget"`
	BootSourceOverrideTargetAllowableValues  []ComputerSystemBootSource                     `json:"BootSourceOverrideTarget@Redfish.AllowableValues"`
}

func (s redfishServer) bootSourceOverrideEnabledValues() []ComputerSystemV1290BootSourceOverrideEnabled {
	if s.profile.VirtualMedia.BootOverrideOnce {
		return []ComputerSystemV1290BootSourceOverrideEnabled{
			ComputerSystemV1290BootSourceOverrideEnabledDisabled,
			ComputerSystemV1290BootSourceOverrideEnabledOnce,
			ComputerSystemV1290BootSourceOverrideEnabledContinuous,
		}
	}

	return []ComputerSystemV1290BootSourceOverrideEnabled{
		ComputerSystemV1290BootSourceOverrideEnabledDisabled,
		ComputerSystemV1290BootSourceOverrideEnabledContinuous,
	}
}

func (s redfishServer) bootSourceOverrideTargetValues() []ComputerSystemBootSource {
	values := []ComputerSystemBootSource{ComputerSystemBootSourceNone}

	for _, mediaType := range s.profile.VirtualMedia.MediaTypes {
		target := bootSourceOfMedia(mediaType)
		if !slices.Contains(values, target) {
			values = append(values, target)
		}
	}

	return values
}

func bootSourceOfMedia(mediaType profile.MediaType) ComputerSystemBootSource {
	if mediaType.IsOptical() {
		return ComputerSystemBootSourceCd
	}

	return ComputerSystemBootSourceUsb
}

type computerSystemPatchRequest struct {
	Boot *struct {
		BootSourceOverrideEnabled *ComputerSystemV1290BootSourceOverrideEnabled `json:"BootSourceOverrideEnabled"`
		BootSourceOverrideTarget  *ComputerSystemBootSource                     `json:"BootSourceOverrideTarget"`
	} `json:"Boot"`
}

func (s redfishServer) PatchRedfishV1SystemsComputerSystemID(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	request := computerSystemPatchRequest{}
	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	getSystem := func(w http.ResponseWriter, r *http.Request) {
		s.GetRedfishV1SystemsComputerSystemID(w, r, computerSystemID)
	}

	if request.Boot == nil || (request.Boot.BootSourceOverrideEnabled == nil && request.Boot.BootSourceOverrideTarget == nil) {
		s.respondPatch(w, r, getSystem)
		return
	}

	instance, _, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	// The inserted media decides the target that boots from it. Without media, setBootOverride refuses the override.
	device, inserted := instance.Devices[bootMediaDeviceName]
	mediaTarget := bootSourceOfMedia(deviceMediaType(device))

	enabled := bootOverride(instance)
	target := ComputerSystemBootSourceNone
	if enabled != ComputerSystemV1290BootSourceOverrideEnabledDisabled {
		target = mediaTarget
	}

	if request.Boot.BootSourceOverrideEnabled != nil {
		enabled = *request.Boot.BootSourceOverrideEnabled
	}

	if request.Boot.BootSourceOverrideTarget != nil {
		target = *request.Boot.BootSourceOverrideTarget
	}

	if !slices.Contains(s.bootSourceOverrideEnabledValues(), enabled) {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("BootSourceOverrideEnabled value %q is not supported", enabled))
		return
	}

	if !slices.Contains(s.bootSourceOverrideTargetValues(), target) {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("BootSourceOverrideTarget value %q is not supported", target))
		return
	}

	// A disabled override ignores the target, an enabled one needs it.
	override := enabled != ComputerSystemV1290BootSourceOverrideEnabledDisabled
	if override && inserted && target != mediaTarget {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("BootSourceOverrideEnabled %q requires BootSourceOverrideTarget %q", enabled, mediaTarget))
		return
	}

	err = s.setBootOverride(enabled)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	s.respondPatch(w, r, getSystem)
}

func (s redfishServer) PutRedfishV1SystemsComputerSystemID(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) PostRedfishV1SystemsComputerSystemIDActionsComputerSystemReset(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	request := ComputerSystemV1290ResetRequestBody{}
	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	if request.ResetType == nil {
		responseErrWithMessage(w, http.StatusBadRequest, "reset type is required")
		return
	}

	if len(s.profile.Power.ResetTypes) > 0 && !slices.Contains(s.profile.Power.ResetTypes, profile.ResetType(*request.ResetType)) {
		message := fmt.Sprintf("reset type %q is not supported", *request.ResetType)
		responseRedfishError(w, http.StatusBadRequest, message, redfishMessage{
			MessageID:         baseRegistry + "ActionParameterValueNotInList",
			Message:           message,
			MessageArgs:       []string{string(*request.ResetType), "ResetType", "ComputerSystem.Reset"},
			RelatedProperties: []string{"#/ResetType"},
		})

		return
	}

	var action string
	var force bool
	var noopStatus string
	switch *request.ResetType {
	case ResourceResetTypeOn:
		action = "start"
		noopStatus = "Running"

	case ResourceResetTypeForceOn:
		action = "start"
		force = true
		noopStatus = "Running"

	case ResourceResetTypeGracefulShutdown:
		action = "stop"
		noopStatus = "Stopped"

	case ResourceResetTypeForceOff:
		action = "stop"
		force = true
		noopStatus = "Stopped"

	case ResourceResetTypeGracefulRestart:
		action = "restart"

	case ResourceResetTypeForceRestart:
		action = "restart"
		force = true

	default:
		responseErrWithMessage(w, http.StatusBadRequest, "reset type not supported")
		return
	}

	// Like on real BMCs, the refusal is synchronous, also with a task answer.
	refused, err := s.refuseRedundantReset(noopStatus)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	if refused != nil {
		message := fmt.Sprintf("the system is %s already", strings.ToLower(noopStatus))
		responseRedfishError(w, refused.Status, message, redfishMessage{MessageID: refused.MessageID, Message: message})

		return
	}

	// Without a delay, the reset runs in the request, so the client learns about a failure.
	if s.profile.Power.Response != profile.PowerResponseTask && s.resetDelay(action) <= 0 {
		err = s.reset(r.Context(), action, force, noopStatus)
		if err != nil {
			respondStatusError(w, err)
			return
		}

		responseDone(w, s.profile.Power.Response, successMessage())

		return
	}

	if !s.resetMu.TryLock() {
		message := "a reset is in progress"
		responseRedfishError(w, http.StatusConflict, message, redfishMessage{MessageID: baseRegistry + "ResourceInUse", Message: message})

		return
	}

	if s.profile.Power.Response != profile.PowerResponseTask {
		// Like a real BMC, the answer comes at once and the power state changes after the delay.
		// So a client that polls right after the answer still sees the old power state.
		admitted := s.goBackground(func() {
			defer s.resetMu.Unlock()

			err := s.reset(s.ctx, action, force, noopStatus)
			if err != nil {
				log.Printf("reset of instance %q failed after the answer: %v", s.instanceName, err)
			}
		})
		if !admitted {
			s.resetMu.Unlock()
			s.respondShuttingDown(w, "reset")

			return
		}

		responseDone(w, s.profile.Power.Response, successMessage())

		return
	}

	taskID := s.tasks.create(fmt.Sprintf("/redfish/v1/Systems/%s", s.instanceName), TaskV174TaskStateRunning)

	// The reset outlives the request, so it stops with the server context.
	admitted := s.goBackground(func() {
		defer s.resetMu.Unlock()

		err := s.reset(s.ctx, action, force, noopStatus)
		if err != nil {
			s.tasks.fail(taskID, errorMessages(err)...)
			return
		}

		s.tasks.complete(taskID)
	})
	if !admitted {
		s.resetMu.Unlock()
		s.tasks.fail(taskID, errorMessages(errShuttingDown)...)
		s.respondShuttingDown(w, "reset")

		return
	}

	responseAccepted(w, taskMonitorPath(taskID))
}

func (s redfishServer) refuseRedundantReset(noopStatus string) (*profile.ErrorShape, error) {
	var shape *profile.ErrorShape

	switch noopStatus {
	case "Stopped":
		shape = s.profile.Power.RedundantResetErrors.Off

	case "Running":
		shape = s.profile.Power.RedundantResetErrors.On
	}

	if shape == nil {
		return nil, nil
	}

	instance, _, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		return nil, err
	}

	if instance.Status != noopStatus {
		return nil, nil
	}

	return shape, nil
}

func (s redfishServer) resetDelay(action string) time.Duration {
	// A restart first turns the system off, so it waits the delay of off.
	if action == "start" {
		return s.profile.Scaled(s.profile.Power.Delay.On)
	}

	return s.profile.Scaled(s.profile.Power.Delay.Off)
}

func (s redfishServer) reset(ctx context.Context, action string, force bool, noopStatus string) error {
	err := s.wait(ctx, s.resetDelay(action))
	if err != nil {
		return err
	}

	s.powerMu.Lock()
	defer s.powerMu.Unlock()

	applyOnReset := s.profile.BIOS.Pending || !s.profile.SecureBoot.EnableRequiresPowerOff || s.profile.SecureBoot.ResetKeys.Applies == profile.ResetKeysAppliesOnReset

	if noopStatus != "" || applyOnReset {
		instance, _, err := s.client.GetInstance(s.instanceName)
		if err != nil {
			return err
		}

		if instance.Status == noopStatus {
			return nil
		}

		// Firmware applies staged settings on the next boot, so a power off leaves them staged.
		if applyOnReset && action != "stop" {
			action, err = s.applyPendingOnReset(instance, action, force)
			if err != nil {
				s.keyResetView.show()
				return err
			}
		}
	}

	// A power off, or a failed power on, shows a key reset at once.
	err = s.changeInstanceState(action, force)
	if err != nil || action == "stop" {
		s.keyResetView.show()
		return err
	}

	s.resets.poweredOn(s.now())
	s.openUnreachable(s.now())
	s.keyResetView.poweredOn(s.now(), s.profile.Scaled(s.profile.SecureBoot.ResetKeys.VisibleAfter))

	// The power state changed already. An error would make the client reset again.
	err = s.startPowerCycle()
	if err != nil {
		log.Printf("power cycle of instance %q after a secure boot change: %v", s.instanceName, err)
	}

	if !s.profile.VirtualMedia.BootOverrideOnce {
		return nil
	}

	// The power state changed already. An error would make the client reset again.
	err = s.consumeBootOnce(s.now())
	if err != nil {
		log.Printf("drop the one time boot override of instance %q: %v", s.instanceName, err)
	}

	return nil
}

func (s redfishServer) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-s.ctx.Done():
		return s.ctx.Err()

	case <-timer.C:
		return nil
	}
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDBios(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	instance, _, err := s.client.GetInstance(computerSystemID)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	biosAttributes := s.bios.attributes(instance)

	supportedApplyTimes := make([]SettingsV150ApplyTime, 0, len(s.profile.BIOS.ApplyTime.Supported))
	for _, applyTime := range s.profile.BIOS.ApplyTime.Supported {
		supportedApplyTimes = append(supportedApplyTimes, SettingsV150ApplyTime(applyTime))
	}

	settings := SettingsV150Settings{
		SettingsObject: &OdataV4IdRef{
			OdataID: ref(s.biosPath() + "/Settings"),
		},
		SupportedApplyTimes: refNonEmpty(supportedApplyTimes),
	}

	applied, err := time.Parse(time.RFC3339Nano, instance.Config[biosAppliedKey])
	if err == nil {
		settings.Time = &applied
	}

	response(w, BiosV130Bios{
		RedfishSettings:   &settings,
		OdataID:           ref(s.biosPath()),
		OdataType:         ref("#Bios.v1_3_0.Bios"),
		AttributeRegistry: refNonZero(s.profile.BIOS.Registry.ID),
		Attributes:        &biosAttributes,
		ID:                "Bios",
		Name:              "BIOS Configuration Current Settings",
	})
}

func (s redfishServer) PatchRedfishV1SystemsComputerSystemIDBios(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	// Real BMCs only take changes on the settings object, if they have one.
	if s.profile.BIOS.SettingsObject {
		w.Header().Set("Allow", http.MethodGet)
		respondStatusError(w, propertyError(http.StatusMethodNotAllowed, baseRegistry+"PropertyNotWritable", "#/Attributes", []string{"Attributes"}, "bios attributes are written on %s", s.biosPath()+"/Settings"))

		return
	}

	s.patchBIOSSettings(w, r)
}

type biosSettingsRequest struct {
	Attributes        map[string]any     `json:"Attributes"`
	SettingsApplyTime *settingsApplyTime `json:"@Redfish.SettingsApplyTime"`
}

func (s redfishServer) patchBIOSSettings(w http.ResponseWriter, r *http.Request) {
	request := biosSettingsRequest{}
	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	if len(request.Attributes) == 0 {
		responseNoContent(w)
		return
	}

	applyTime, err := s.bios.applyTime(request.SettingsApplyTime)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	if applyTime == profile.ApplyTimeOnReset {
		taskID, err := s.stageBIOS(request.Attributes, applyTime)
		if err != nil {
			respondStatusError(w, err)
			return
		}

		s.respondBIOSPatch(w, r, taskID)

		return
	}

	err = s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		if s.bios.requiresStop(request.Attributes) && instance.Status != "Stopped" {
			return false, statusErrorf(http.StatusConflict, "instance %q is not stopped", s.instanceName)
		}

		return true, s.bios.apply(instance, put, request.Attributes)
	})
	if err != nil {
		respondStatusError(w, err)
		return
	}

	s.respondBIOSPatch(w, r, s.tasks.create(s.biosPath(), TaskV174TaskStateCompleted))
}

func (s redfishServer) respondBIOSPatch(w http.ResponseWriter, r *http.Request, taskID string) {
	switch s.profile.BIOS.PatchResponse {
	case profile.PatchResponseTask:
		t, _ := s.tasks.get(taskID)

		w.Header().Set("Location", taskPath(t.id))
		w.WriteHeader(http.StatusAccepted)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(taskResource(t))

	case profile.PatchResponseOK:
		s.GetRedfishV1SystemsComputerSystemIDBios(w, r, s.instanceName)

	case profile.PatchResponseNoContent:
		responseNoContent(w)

	default:
		responseAccepted(w, taskMonitorPath(taskID))
	}
}

func (s redfishServer) biosPath() string {
	return fmt.Sprintf("/redfish/v1/Systems/%s/Bios", s.instanceName)
}

// GetRedfishV1TaskMonitorsTaskID serves the task monitor of a task. The generated routes do not include it.
func (s redfishServer) GetRedfishV1TaskMonitorsTaskID(w http.ResponseWriter, r *http.Request, taskID string) {
	t, ok := s.tasks.get(taskID)
	if !ok {
		responseErr(w, http.StatusNotFound)
		return
	}

	switch {
	case !taskEnded(t.state):
		responseTaskRunning(w, t, s.profile.Scaled(taskRetryAfter))

	case t.state == TaskV174TaskStateCompleted && t.target == s.biosPath():
		// A completed task monitor answers with the resulting resource.
		s.GetRedfishV1SystemsComputerSystemIDBios(w, r, s.instanceName)

	default:
		response(w, taskResource(t))
	}
}

func (s redfishServer) PutRedfishV1SystemsComputerSystemIDBios(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	responseNotImplemented(w)
}

type biosSettings struct {
	BiosV130Bios

	SettingsApplyTime *settingsApplyTime `json:"@Redfish.SettingsApplyTime,omitempty"`
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDBiosSettings(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.profile.BIOS.SettingsObject {
		s.GetRedfishV1SystemsComputerSystemIDBios(w, r, computerSystemID)
		return
	}

	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	instance, _, err := s.client.GetInstance(computerSystemID)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	staged, err := s.bios.pending(instance)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	settings := biosSettings{
		BiosV130Bios: BiosV130Bios{
			OdataID:           ref(s.biosPath() + "/Settings"),
			OdataType:         ref("#Bios.v1_3_0.Bios"),
			AttributeRegistry: refNonZero(s.profile.BIOS.Registry.ID),
			Attributes:        &BiosV130Attributes{},
			ID:                "Settings",
			Name:              "BIOS Configuration Pending Settings",
		},
	}

	if staged != nil {
		settings.Attributes = &staged.Attributes
		settings.SettingsApplyTime = &settingsApplyTime{ApplyTime: staged.ApplyTime}
	}

	response(w, settings)
}

func (s redfishServer) PatchRedfishV1SystemsComputerSystemIDBiosSettings(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	s.patchBIOSSettings(w, r)
}

func (s redfishServer) PutRedfishV1SystemsComputerSystemIDBiosSettings(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDProcessors(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	instance, _, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	cpuNo := instanceCPUCount(instance)

	cpuMembers := make([]OdataV4IdRef, 0, cpuNo)
	for i := range cpuNo {
		cpuMembers = append(cpuMembers, OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/Processors/%d", s.instanceName, i)),
		})
	}

	response(w, ProcessorCollectionProcessorCollection{
		OdataID:           ref(fmt.Sprintf("/redfish/v1/Systems/%s/Processors", s.instanceName)),
		OdataType:         ref("#ProcessorCollection.ProcessorCollection"),
		Members:           &cpuMembers,
		MembersOdataCount: ref(cpuNo),
		Name:              "Processors",
	})
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDProcessorsProcessorID(w http.ResponseWriter, r *http.Request, computerSystemID string, processorIDStr string) {
	instance, ok := s.validateProcessorID(w, computerSystemID, processorIDStr)
	if !ok {
		return
	}

	processorArchitecture := &ProcessorV1240Processor_ProcessorArchitecture{}
	instructionSet := &ProcessorV1240Processor_InstructionSet{}
	switch instance.Architecture {
	case "x86_64":
		_ = processorArchitecture.FromProcessorV1240ProcessorArchitecture(ProcessorV1240ProcessorArchitectureX86)
		_ = instructionSet.FromProcessorV1240InstructionSet(ProcessorV1240InstructionSetX8664)

	case "aarch64":
		_ = processorArchitecture.FromProcessorV1240ProcessorArchitecture(ProcessorV1240ProcessorArchitectureARM)
		_ = instructionSet.FromProcessorV1240InstructionSet(ProcessorV1240InstructionSetARMA64)
	}

	processorType := ProcessorV1240Processor_ProcessorType{}
	_ = processorType.FromProcessorV1240ProcessorType(ProcessorV1240ProcessorTypeCPU)

	// Incus does not report the vCPU vendor, so use the host CPU instead.
	socket, err := s.serverCPUSocket(instance)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	response(w, ProcessorV1240Processor{
		OdataID:   ref(fmt.Sprintf("/redfish/v1/Systems/%s/Processors/%s", s.instanceName, processorIDStr)),
		OdataType: ref("#Processor.v1_24_0.Processor"),

		ID:                    processorIDStr,
		Name:                  "Processor",
		Manufacturer:          refNonZero(socket.Vendor),
		Model:                 refNonZero(socket.Name),
		ProcessorType:         &processorType,
		ProcessorArchitecture: processorArchitecture,
		InstructionSet:        instructionSet,
	})
}

// serverCPUSocket returns the first CPU socket of the instance's Incus server.
func (s redfishServer) serverCPUSocket(instance *incusapi.Instance) (incusapi.ResourcesCPUSocket, error) {
	client := s.client

	if instance.Location != "" && instance.Location != "none" {
		client = s.client.UseTarget(instance.Location)
	}

	resources, err := client.GetServerResources()
	if err != nil {
		return incusapi.ResourcesCPUSocket{}, err
	}

	if len(resources.CPU.Sockets) == 0 {
		return incusapi.ResourcesCPUSocket{}, nil
	}

	return resources.CPU.Sockets[0], nil
}

func (s redfishServer) PatchRedfishV1SystemsComputerSystemIDProcessorsProcessorID(w http.ResponseWriter, r *http.Request, computerSystemID string, processorID string) {
	_, ok := s.validateProcessorID(w, computerSystemID, processorID)
	if !ok {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) PutRedfishV1SystemsComputerSystemIDProcessorsProcessorID(w http.ResponseWriter, r *http.Request, computerSystemID string, processorID string) {
	_, ok := s.validateProcessorID(w, computerSystemID, processorID)
	if !ok {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) validateProcessorID(w http.ResponseWriter, computerSystemID string, processorIDStr string) (*incusapi.Instance, bool) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return nil, false
	}

	processorID, err := strconv.ParseInt(processorIDStr, 10, 64)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return nil, false
	}

	instance, _, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		respondStatusError(w, err)
		return nil, false
	}

	cpuNo := instanceCPUCount(instance)

	if processorID < 0 || processorID >= cpuNo {
		responseErr(w, http.StatusNotFound)
		return nil, false
	}

	return instance, true
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDSecureBoot(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	instance, _, err := s.client.GetInstance(computerSystemID)
	if err != nil {
		respondStatusError(w, err)
		return
	}

	state, err := s.secureBootState(instance)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	running := instance.Status == "Running"

	hidden, ok := s.keyResetView.hidden(s.now(), running)
	if ok {
		state = hidden
	}

	currentBootType := SecureBootV121SecureBootCurrentBootTypeDisabled
	if state.currentlyEnabled && running {
		currentBootType = SecureBootV121SecureBootCurrentBootTypeEnabled
	}

	secureBootCurrentBootType := SecureBootV121SecureBoot_SecureBootCurrentBoot{}
	_ = secureBootCurrentBootType.FromSecureBootV121SecureBootCurrentBootType(currentBootType)

	secureBootMode := SecureBootV121SecureBoot_SecureBootMode{}
	_ = secureBootMode.FromSecureBootV121SecureBootModeType(state.mode)

	response(w, secureBootResponse{
		SecureBootV121SecureBoot: SecureBootV121SecureBoot{
			OdataID:               ref(s.secureBootPath()),
			OdataType:             ref("#SecureBoot.v1_2_1.SecureBoot"),
			ID:                    "SecureBoot",
			Name:                  "UEFI Secure Boot",
			SecureBootCurrentBoot: &secureBootCurrentBootType,
			SecureBootDatabases: &OdataV4IdRef{
				OdataID: ref(s.secureBootPath() + "/SecureBootDatabases"),
			},
			SecureBootEnable: ref(state.enabled),
			SecureBootMode:   &secureBootMode,
		},
		Actions: s.secureBootActions(),
	})
}

func (s redfishServer) secureBootState(instance *incusapi.Instance) (secureBootState, error) {
	state := secureBootState{
		currentlyEnabled: incusutil.IsTrueOrEmpty(instance.ExpandedConfig["security.secureboot"]),
		mode:             SetupMode,
	}

	// Like firmware, report the requested setting, while the current boot shows the setting in effect.
	state.enabled = state.currentlyEnabled

	requested, ok := instance.Config[secureBootEnableKey]
	if ok {
		state.enabled = incusutil.IsTrue(requested)
	}

	if !s.client.HasExtension(nvramExtension) {
		return state, nil
	}

	enrolled, err := s.isPlatformKeyEnrolled()
	if err != nil {
		return secureBootState{}, err
	}

	if enrolled {
		state.mode = UserMode
	}

	return state, nil
}

func (s redfishServer) isPlatformKeyEnrolled() (bool, error) {
	vars, err := s.client.GetInstanceNVRAMGUID(s.instanceName, uefi.EfiGlobalVariableGuid)
	if incusapi.StatusErrorCheck(err, http.StatusNotFound) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	platformKey, ok := vars["PK"]
	if !ok || platformKey == nil {
		return false, nil
	}

	return len(platformKey.Binary) > 0, nil
}

func (s redfishServer) PatchRedfishV1SystemsComputerSystemIDSecureBoot(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	request := SecureBootV121SecureBoot{}

	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	getSecureBoot := func(w http.ResponseWriter, r *http.Request) {
		s.GetRedfishV1SystemsComputerSystemIDSecureBoot(w, r, computerSystemID)
	}

	// The remaining properties of the resource are read only.
	if request.SecureBootEnable == nil {
		s.respondPatch(w, r, getSecureBoot)
		return
	}

	enable := strconv.FormatBool(*request.SecureBootEnable)

	var running bool

	err = s.updateInstance(func(instance *incusapi.Instance, put *incusapi.InstancePut) (bool, error) {
		running = instance.Status != "Stopped"
		if running && s.profile.SecureBoot.EnableRequiresPowerOff {
			return false, statusErrorf(http.StatusConflict, "instance %q is not stopped", s.instanceName)
		}

		if put.Config == nil {
			put.Config = map[string]string{}
		}

		// Incus changes secure boot of a stopped instance only, so the next reset applies it.
		if running {
			put.Config[secureBootEnableKey] = enable
			return true, nil
		}

		s.markSecureBootEnable(instance, put, enable)
		put.Config["security.secureboot"] = enable
		delete(put.Config, secureBootEnableKey)

		return true, nil
	})
	if err != nil {
		respondStatusError(w, err)
		return
	}

	if running {
		s.respondPatch(w, r, getSecureBoot, s.resetRequiredMessage())
		return
	}

	s.respondPatch(w, r, getSecureBoot)
}

func (s redfishServer) PutRedfishV1SystemsComputerSystemIDSecureBoot(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabases(w http.ResponseWriter, r *http.Request, computerSystemID string) {
	if !s.validateComputerSystemID(w, computerSystemID) {
		return
	}

	members := make([]OdataV4IdRef, 0, len(secureBootDatabases))
	for _, db := range secureBootDatabases {
		members = append(members, OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s", s.instanceName, db.id)),
		})
	}

	response(w, SecureBootDatabaseCollectionSecureBootDatabaseCollection{
		OdataID:           ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases", s.instanceName)),
		OdataType:         ref("#SecureBootDatabaseCollection.SecureBootDatabaseCollection"),
		Members:           &members,
		MembersOdataCount: ref(OdataV4Count(len(members))),
		Name:              "UEFI SecureBoot Database Collection",
	})
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseID(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	response(w, SecureBootDatabaseV103SecureBootDatabase{
		OdataID:   ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s", s.instanceName, db.id)),
		OdataType: ref("#SecureBootDatabase.v1_0_3.SecureBootDatabase"),
		Certificates: &OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Certificates", s.instanceName, db.id)),
		},
		Signatures: &OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Signatures", s.instanceName, db.id)),
		},
		DatabaseID: ref(db.id),
		ID:         db.id,
		Name:       fmt.Sprintf("%s - database", db.id),
	})
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDCertificates(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	lists, _, _, err := s.getSignatureDatabase(db)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	empty, err := s.databasesEmpty()
	if err != nil {
		respondStatusError(w, err)
		return
	}

	if empty {
		lists = nil
	}

	certificates, err := s.signatureRefs(db, lists, true)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	members := make([]OdataV4IdRef, 0, len(certificates))
	for _, certificate := range certificates {
		members = append(members, OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Certificates/%s", s.instanceName, db.id, certificate.id)),
		})
	}

	response(w, CertificateCollectionCertificateCollection{
		OdataID:           ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Certificates", s.instanceName, db.id)),
		OdataType:         ref("#CertificateCollection.CertificateCollection"),
		Members:           &members,
		MembersOdataCount: ref(OdataV4Count(len(members))),
		Name:              "Certificate Collection",
	})
}

func (s redfishServer) PostRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDCertificates(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.databaseWritable(w) {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	request := CertificateV1110Certificate{}

	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	if request.CertificateType != nil {
		certificateType, err := request.CertificateType.AsCertificateCertificateType()
		if err != nil || certificateType != PEM {
			responseErrWithMessage(w, http.StatusBadRequest, "only PEM encoded certificates are supported")
			return
		}
	}

	if request.CertificateString == nil || *request.CertificateString == "" {
		responseErrWithMessage(w, http.StatusBadRequest, "CertificateString is required")
		return
	}

	der, err := pemToDER(*request.CertificateString)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	owner := deref(request.UefiSignatureOwner)
	if owner == "" {
		owner = uuid.Nil.String()
	}

	owner, err = uefi.ParseGUID(owner)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("invalid UefiSignatureOwner: %v", err))
		return
	}

	certificateID, err := s.addSignature(db, signatureList{
		Type:    "x509",
		Entries: []signatureEntry{{Owner: owner, Data: der}},
	}, true)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	if s.profile.SecureBoot.DatabaseAddResponse == profile.DatabaseAddResponseNoContent {
		responseNoContent(w)
		return
	}

	location := fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Certificates/%s", s.instanceName, db.id, certificateID)

	responseCreated(w, location, s.certificateResource(db, signatureRef{id: certificateID, entry: signatureEntry{Owner: owner, Data: der}}))
}

func (s redfishServer) DeleteRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDCertificatesCertificateID(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string, certificateID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.databaseWritable(w) {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	err := s.deleteSignature(db, certificateID, true)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	responseDone(w, s.profile.SecureBoot.DatabaseDeleteResponse, s.resetRequiredMessage())
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDCertificatesCertificateID(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string, certificateID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	lists, _, _, err := s.getSignatureDatabase(db)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	refs, err := s.signatureRefs(db, lists, true)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	certificate, ok := lookupSignature(refs, certificateID)
	if !ok {
		responseErr(w, http.StatusNotFound)
		return
	}

	response(w, s.certificateResource(db, certificate))
}

// certificateResource builds the Redfish representation of an X.509 signature entry.
func (s redfishServer) certificateResource(db secureBootDatabase, certificate signatureRef) CertificateV1110Certificate {
	certificateType := CertificateV1110Certificate_CertificateType{}
	_ = certificateType.FromCertificateCertificateType(PEM)

	certificateUsageType := CertificateV1110Certificate_CertificateUsageTypes_Item{}
	_ = certificateUsageType.FromCertificateCertificateUsageType(CertificateCertificateUsageTypeBIOS)

	resource := CertificateV1110Certificate{
		OdataID:                  ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Certificates/%s", s.instanceName, db.id, certificate.id)),
		OdataType:                ref("#Certificate.v1_11_0.Certificate"),
		CertificateString:        ref(derToPEM(certificate.entry.Data)),
		CertificateType:          ref(certificateType),
		CertificateUsageTypes:    &[]CertificateV1110Certificate_CertificateUsageTypes_Item{certificateUsageType},
		Fingerprint:              ref(fingerprint(certificate.entry.Data)),
		FingerprintHashAlgorithm: ref("SHA256"),
		UefiSignatureOwner:       ref(certificate.entry.Owner),
		ID:                       certificate.id,
		Name:                     "SecureBoot Certificate",
	}

	// A signature database may contain entries we cannot parse, report those as is.
	parsed, err := x509.ParseCertificate(certificate.entry.Data)
	if err != nil {
		return resource
	}

	resource.ValidNotBefore = ref(parsed.NotBefore)
	resource.ValidNotAfter = ref(parsed.NotAfter)
	resource.SerialNumber = ref(parsed.SerialNumber.String())
	resource.SignatureAlgorithm = ref(parsed.SignatureAlgorithm.String())
	resource.Subject = certificateIdentifier(parsed.Subject)
	resource.Issuer = certificateIdentifier(parsed.Issuer)

	return resource
}

// certificateIdentifier converts an X.509 name into its Redfish representation.
func certificateIdentifier(name pkix.Name) *CertificateV1110Identifier {
	identifier := CertificateV1110Identifier{
		DisplayString: ref(name.String()),
	}

	if name.CommonName != "" {
		identifier.CommonName = ref(name.CommonName)
	}

	if len(name.Organization) > 0 {
		identifier.Organization = ref(name.Organization[0])
	}

	if len(name.OrganizationalUnit) > 0 {
		identifier.OrganizationalUnit = ref(name.OrganizationalUnit[0])
	}

	if len(name.Locality) > 0 {
		identifier.City = ref(name.Locality[0])
	}

	if len(name.Province) > 0 {
		identifier.State = ref(name.Province[0])
	}

	if len(name.Country) > 0 {
		identifier.Country = ref(name.Country[0])
	}

	return &identifier
}

func (s redfishServer) PatchRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDCertificatesCertificateID(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string, certificateID string) {
	_, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) PutRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDCertificatesCertificateID(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string, certificateID string) {
	_, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	responseNotImplemented(w)
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDSignatures(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	lists, _, _, err := s.getSignatureDatabase(db)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	empty, err := s.databasesEmpty()
	if err != nil {
		respondStatusError(w, err)
		return
	}

	if empty {
		lists = nil
	}

	signatures, err := s.signatureRefs(db, lists, false)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	members := make([]OdataV4IdRef, 0, len(signatures))
	for _, signature := range signatures {
		members = append(members, OdataV4IdRef{
			OdataID: ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Signatures/%s", s.instanceName, db.id, signature.id)),
		})
	}

	response(w, SignatureCollectionSignatureCollection{
		OdataID:           ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Signatures", s.instanceName, db.id)),
		OdataType:         ref("#SignatureCollection.SignatureCollection"),
		Members:           &members,
		MembersOdataCount: ref(OdataV4Count(len(members))),
		Name:              "Signature Collection",
	})
}

// The DMTF schema marks the signature collection as not insertable. We accept the
// insertion anyway, as it is the only way to add a hash to a signature database.
func (s redfishServer) PostRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDSignatures(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.databaseWritable(w) {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	request := SignatureV103Signature{}

	err := json.NewDecoder(r.Body).Decode(&request)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, err.Error())
		return
	}

	if request.SignatureTypeRegistry != nil {
		registry, err := request.SignatureTypeRegistry.AsSignatureSignatureTypeRegistry()
		if err != nil || registry != SignatureSignatureTypeRegistryUEFI {
			responseErrWithMessage(w, http.StatusBadRequest, "only the UEFI signature type registry is supported")
			return
		}
	}

	signatureType, ok := signatureTypeFromName(deref(request.SignatureType))
	if !ok {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("unsupported signature type %q", deref(request.SignatureType)))
		return
	}

	data, err := hex.DecodeString(strings.TrimPrefix(deref(request.SignatureString), "0x"))
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("SignatureString must be hex encoded: %v", err))
		return
	}

	if len(data) == 0 {
		responseErrWithMessage(w, http.StatusBadRequest, "SignatureString is required")
		return
	}

	owner := deref(request.UefiSignatureOwner)
	if owner == "" {
		owner = uuid.Nil.String()
	}

	owner, err = uefi.ParseGUID(owner)
	if err != nil {
		responseErrWithMessage(w, http.StatusBadRequest, fmt.Sprintf("invalid UefiSignatureOwner: %v", err))
		return
	}

	signatureID, err := s.addSignature(db, signatureList{
		Type:    signatureType,
		Entries: []signatureEntry{{Owner: owner, Data: data}},
	}, false)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	if s.profile.SecureBoot.DatabaseAddResponse == profile.DatabaseAddResponseNoContent {
		responseNoContent(w)
		return
	}

	location := fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Signatures/%s", s.instanceName, db.id, signatureID)

	responseCreated(w, location, s.signatureResource(db, signatureRef{
		id:        signatureID,
		entry:     signatureEntry{Owner: owner, Data: data},
		entryType: signatureType,
	}))
}

func (s redfishServer) GetRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDSignaturesSignatureID(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string, signatureID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	lists, _, _, err := s.getSignatureDatabase(db)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	refs, err := s.signatureRefs(db, lists, false)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	signature, ok := lookupSignature(refs, signatureID)
	if !ok {
		responseErr(w, http.StatusNotFound)
		return
	}

	response(w, s.signatureResource(db, signature))
}

func (s redfishServer) DeleteRedfishV1SystemsComputerSystemIDSecureBootSecureBootDatabasesDatabaseIDSignaturesSignatureID(w http.ResponseWriter, r *http.Request, computerSystemID string, databaseID string, signatureID string) {
	db, ok := s.validateDatabaseID(w, computerSystemID, databaseID)
	if !ok {
		return
	}

	if !s.databaseWritable(w) {
		return
	}

	if !s.hasNVRAMSupport(w) {
		return
	}

	err := s.deleteSignature(db, signatureID, false)
	if err != nil {
		respondNVRAMError(w, err)
		return
	}

	responseDone(w, s.profile.SecureBoot.DatabaseDeleteResponse, s.resetRequiredMessage())
}

// signatureResource builds the Redfish representation of a non certificate signature entry.
func (s redfishServer) signatureResource(db secureBootDatabase, signature signatureRef) SignatureV103Signature {
	registry := SignatureV103Signature_SignatureTypeRegistry{}
	_ = registry.FromSignatureSignatureTypeRegistry(SignatureSignatureTypeRegistryUEFI)

	return SignatureV103Signature{
		OdataID:               ref(fmt.Sprintf("/redfish/v1/Systems/%s/SecureBoot/SecureBootDatabases/%s/Signatures/%s", s.instanceName, db.id, signature.id)),
		OdataType:             ref("#Signature.v1_0_3.Signature"),
		SignatureString:       ref(strings.ToUpper(hex.EncodeToString(signature.entry.Data))),
		SignatureType:         ref(signatureTypeName(signature.entryType)),
		SignatureTypeRegistry: &registry,
		UefiSignatureOwner:    ref(signature.entry.Owner),
		ID:                    signature.id,
		Name:                  "SecureBoot Signature",
	}
}

// addSignature appends an entry to a signature database and returns its Redfish ID.
// The entry always gets its own signature list, because the Incus encoder requires all
// entries of a list to have the same size.
func (s redfishServer) addSignature(db secureBootDatabase, list signatureList, certificate bool) (string, error) {
	lists, variable, etag, err := s.getSignatureDatabaseForUpdate(db)
	if err != nil {
		return "", err
	}

	for _, existing := range collectSignatures(lists, certificate) {
		if bytes.Equal(existing.entry.Data, list.Entries[0].Data) {
			return "", statusErrorf(http.StatusConflict, "the signature database %q already contains this entry", db.id)
		}
	}

	lists = append(lists, list)

	err = s.putSignatureDatabase(db, lists, variable, etag)
	if err != nil {
		return "", err
	}

	hash := signatureID(list.Type, list.Entries[0].Data)

	refs, err := s.signatureRefs(db, lists, certificate)
	if err != nil {
		return "", err
	}

	for _, added := range refs {
		if added.hash == hash {
			return added.id, nil
		}
	}

	return hash, nil
}

// deleteSignature removes the entries with the given ID from a signature database. Removing
// the last entry of the platform key returns the firmware to setup mode, which is the expected UEFI behaviour.
func (s redfishServer) deleteSignature(db secureBootDatabase, id string, certificate bool) error {
	lists, variable, etag, err := s.getSignatureDatabaseForUpdate(db)
	if err != nil {
		return err
	}

	refs, err := s.signatureRefs(db, lists, certificate)
	if err != nil {
		return err
	}

	signature, ok := lookupSignature(refs, id)
	if !ok {
		return statusErrorf(http.StatusNotFound, "%s", http.StatusText(http.StatusNotFound))
	}

	err = s.putSignatureDatabase(db, removeSignature(lists, signature.hash, certificate), variable, etag)
	if err != nil {
		return err
	}

	return s.forgetSignature(db, signature.hash)
}

// getSignatureDatabaseForUpdate fetches a signature database for modification. Incus only
// allows the UEFI variables of a stopped instance to be changed.
func (s redfishServer) getSignatureDatabaseForUpdate(db secureBootDatabase) ([]signatureList, *incusapi.InstanceNVRAMVariable, string, error) {
	instance, _, err := s.client.GetInstance(s.instanceName)
	if err != nil {
		return nil, nil, "", err
	}

	if instance.Status != "Stopped" {
		return nil, nil, "", statusErrorf(http.StatusConflict, "instance %q is not stopped", s.instanceName)
	}

	return s.getSignatureDatabase(db)
}
