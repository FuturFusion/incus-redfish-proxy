package recording

import (
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FuturFusion/incus-redfish-proxy/internal/profile"
)

const deferredState = "apply-bios-deferred"

const draftRegistryID = "DraftBiosAttributeRegistry.v1_0_0"

var (
	systemPathPattern        = regexp.MustCompile(`^/redfish/v1/systems/[^/]+$`)
	certificatesPathPattern  = regexp.MustCompile(`/securebootdatabases/[^/]+/(certificates|signatures)$`)
	databaseEntryPathPattern = regexp.MustCompile(`/securebootdatabases/[^/]+/(certificates|signatures)/[^/]+$`)
	virtualMediaPathPattern  = regexp.MustCompile(`/virtualmedia/[^/]+$`)
	sequentialIDPattern      = regexp.MustCompile(`^([A-Za-z_.-]*?)([0-9]+)$`)
)

func (r *Recording) where(match func(Exchange) bool) []Exchange {
	var exchanges []Exchange

	for _, e := range r.Exchanges {
		if match(e) {
			exchanges = append(exchanges, e)
		}
	}

	return exchanges
}

func (r *Recording) first(match func(Exchange) bool) (Exchange, bool) {
	index := slices.IndexFunc(r.Exchanges, match)
	if index < 0 {
		return Exchange{}, false
	}

	return r.Exchanges[index], true
}

func (r *Recording) firstAfter(e Exchange, match func(Exchange) bool) (Exchange, bool) {
	return r.first(func(candidate Exchange) bool { return candidate.Sequence > e.Sequence && match(candidate) })
}

func (r *Recording) lastBefore(e Exchange, match func(Exchange) bool) (Exchange, bool) {
	var found Exchange

	ok := false

	for _, candidate := range r.Exchanges {
		if candidate.Sequence >= e.Sequence {
			break
		}

		if match(candidate) {
			found, ok = candidate, true
		}
	}

	return found, ok
}

func isGET(match func(string) bool) func(Exchange) bool {
	return func(e Exchange) bool { return e.Method == http.MethodGet && e.Succeeded() && match(e.Path()) }
}

func isBIOS(p string) bool { return strings.HasSuffix(p, "/bios") }

func isBIOSWrite(p string) bool {
	return isBIOS(p) || strings.HasSuffix(path.Dir(p), "/bios")
}

func isSystem(p string) bool { return systemPathPattern.MatchString(p) }

func isReset(p string) bool { return strings.HasSuffix(p, "/actions/computersystem.reset") }

func isSecureBoot(p string) bool { return strings.HasSuffix(p, "/secureboot") }

func isTask(p string) bool { return strings.Contains(p, "/taskservice/tasks/") }

func isBIOSPatch(e Exchange) bool { return e.Method == http.MethodPatch && isBIOSWrite(e.Path()) }

func isResetPost(e Exchange) bool { return e.Method == http.MethodPost && isReset(e.Path()) }

func errorShape(e Exchange) (string, bool) {
	messageID := e.MessageID()

	err := profile.ErrorShape{Status: e.Status, MessageID: messageID}.Validate()
	if err != nil {
		return "", false
	}

	return yamlError(e.Status, messageID), true
}

func response(e Exchange) value {
	if e.Status == http.StatusAccepted {
		return observed(quote(string(profile.PowerResponseTask)), e)
	}

	return doneResponse(e)
}

func doneResponse(e Exchange) value {
	// A profile knows no other status, so it becomes 204 with a note. The note names the first message ID.
	id := e.MessageID()

	var v value

	switch e.Status {
	case http.StatusNoContent:
		return observed(quote(string(profile.PowerResponseNoContent)), e)

	case http.StatusOK:
		v = observed(quote(okResponse(e)), e)
		if id != "" {
			v = v.withNote("%s", id)
		}

		return v
	}

	v = inferred(quote(string(profile.PowerResponseNoContent)), e).withNote("answered %d", e.Status)
	if id != "" {
		v.note += ", " + id
	}

	return v
}

func okResponse(e Exchange) string {
	var body struct {
		Error *struct{} `json:"error"`
	}

	err := e.ResponseJSON(&body)
	if err == nil && body.Error != nil {
		return profile.AnswerOKError
	}

	return profile.AnswerOK
}

func patchResponse(e Exchange) value {
	var resource struct {
		ODataID string `json:"@odata.id"`
		ID      string `json:"Id"`
	}

	err := e.ResponseJSON(&resource)
	if e.Status == http.StatusOK && err == nil && (resource.ODataID != "" || resource.ID != "") {
		return observed(quote(string(profile.ResourcePatchResponseResource)), e)
	}

	return doneResponse(e)
}

func (d *Draft) bios(rec *Recording) {
	task, ok := rec.first(isTaskResource)
	if ok {
		d.set("bios.task_resource", observed("true", task))
	}

	settingsPending := d.biosSettings(rec)

	patches := rec.where(func(e Exchange) bool { return isBIOSPatch(e) && e.Succeeded() })
	if len(patches) == 0 {
		d.explain("Operations Center sent no BIOS PATCH",
			"bios.patch_response", "bios.task_resource", "bios.settings_object", "bios.pending",
			"bios.apply_time.supported", "bios.apply_time.default", "bios.patch_requires_power_off",
			"bios.registry.id", "bios.errors.unknown_attribute", "bios.errors.deferred_rejected")
		d.biosApplyTime(rec, Exchange{}, settingsPending)

		return
	}

	patch := patches[0]
	settingsObject := !isBIOS(patch.Path())
	d.set("bios.settings_object", observed(yamlBool(settingsObject), patch))

	d.biosPatchResponse(rec, patch)
	d.explain("no GET answered a task resource", "bios.task_resource")

	pending, compared := d.biosPending(rec, patch)
	if !compared {
		pending = settingsPending
	}

	if pending && !settingsObject {
		d.set("bios.settings_object", inferred("true", patch).withNote("the proxy keeps pending attributes in a settings object"))
	}

	d.biosApplyTime(rec, patch, pending)

	sentWhileOff := false

	for _, p := range patches {
		system, ok := rec.lastBefore(p, isGET(isSystem))
		if ok && powerState(system) == "On" {
			d.set("bios.patch_requires_power_off", observed("false", system, p))

			break
		}

		sentWhileOff = sentWhileOff || ok && powerState(system) == "Off"
	}

	if sentWhileOff {
		d.explain("BIOS PATCHes sent only while the server was off", "bios.patch_requires_power_off")
	}

	d.explain("no write to an unknown attribute was recorded", "bios.errors.unknown_attribute")

	d.biosRegistry(rec, patches)
}

func isTaskResource(e Exchange) bool {
	// Some BMCs answer like a task monitor below TaskService.
	var task struct {
		TaskState string `json:"TaskState"`
	}

	return isGET(isTask)(e) && e.ResponseJSON(&task) == nil && task.TaskState != ""
}

func (d *Draft) biosPatchResponse(rec *Recording, patch Exchange) {
	switch patch.Status {
	case http.StatusAccepted:
		location := strings.TrimSuffix(strings.ToLower(patch.ResponseHeader("Location")), "/")
		if isTask(location) {
			polls := rec.where(func(e Exchange) bool { return isGET(isTask)(e) && e.Path() == location })

			task, ok := rec.first(func(e Exchange) bool { return isTaskResource(e) && e.Path() == location })
			if ok {
				d.set("bios.patch_response", observed(string(profile.PatchResponseTask), patch, task))
				d.set("bios.task_resource", observed("true", patch, task))

				return
			}

			if len(polls) == 0 {
				d.set("bios.patch_response", observed(string(profile.PatchResponseTask), patch))
				d.set("bios.task_resource", observed("true", patch))

				return
			}

			d.set("bios.patch_response", observed(string(profile.PatchResponseTaskMonitor), patch, polls[0]).withNote("the task URI answers like a task monitor, without a task body"))

			return
		}

		d.set("bios.patch_response", observed(string(profile.PatchResponseTaskMonitor), patch))

	case http.StatusNoContent:
		d.set("bios.patch_response", observed(quote(string(profile.PatchResponseNoContent)), patch))

	default:
		d.set("bios.patch_response", inferred(quote(string(profile.PatchResponseOK)), patch).withNote("answered %d", patch.Status))
	}
}

func (d *Draft) biosSettings(rec *Recording) bool {
	// A settings object holds the future settings, so it implies that a PATCH stages the attributes.
	var bios struct {
		Settings struct {
			SettingsObject struct {
				ODataID string `json:"@odata.id"`
			} `json:"SettingsObject"`
			SupportedApplyTimes []string `json:"SupportedApplyTimes"`
		} `json:"@Redfish.Settings"`
	}

	get, ok := rec.first(func(e Exchange) bool {
		return isGET(isBIOS)(e) && e.ResponseJSON(&bios) == nil && bios.Settings.SettingsObject.ODataID != ""
	})
	if !ok {
		return false
	}

	d.set("bios.settings_object", observed("true", get))

	note := "a settings object holds the future settings"
	if slices.Equal(bios.Settings.SupportedApplyTimes, []string{string(profile.ApplyTimeOnReset)}) {
		note = "only OnReset is supported"
	}

	d.set("bios.pending", inferred("true", get).withNote("%s", note))

	return true
}

func (d *Draft) biosPending(rec *Recording, patch Exchange) (bool, bool) {
	var request struct {
		Attributes map[string]any `json:"Attributes"`
	}

	err := patch.RequestJSON(&request)
	if err != nil {
		return false, false
	}

	for _, e := range rec.Exchanges {
		if e.Sequence <= patch.Sequence {
			continue
		}

		if isResetPost(e) {
			return false, false
		}

		if !isGET(isBIOS)(e) {
			continue
		}

		var bios struct {
			Attributes map[string]any `json:"Attributes"`
		}

		err := e.ResponseJSON(&bios)
		if err != nil {
			continue
		}

		compared, pending := false, false

		for name, want := range request.Attributes {
			got, ok := bios.Attributes[name]
			if ok {
				compared = true
				pending = pending || !reflect.DeepEqual(got, want)
			}
		}

		if compared {
			d.set("bios.pending", observed(yamlBool(pending), patch, e))

			return pending, true
		}
	}

	return false, false
}

func (d *Draft) biosApplyTime(rec *Recording, patch Exchange, pending bool) {
	var bios struct {
		Settings struct {
			SupportedApplyTimes []string `json:"SupportedApplyTimes"`
		} `json:"@Redfish.Settings"`
	}

	get, ok := rec.first(func(e Exchange) bool {
		return isGET(isBIOS)(e) && e.ResponseJSON(&bios) == nil && len(bios.Settings.SupportedApplyTimes) > 0
	})
	if !ok {
		d.explain("the BMC publishes no SupportedApplyTimes", "bios.apply_time.supported", "bios.apply_time.default")

		return
	}

	var supported, unknown []string

	onResetDropped := false

	for _, applyTime := range bios.Settings.SupportedApplyTimes {
		switch {
		case applyTime == string(profile.ApplyTimeImmediate), applyTime == string(profile.ApplyTimeOnReset) && pending:
			supported = append(supported, applyTime)

		case applyTime == string(profile.ApplyTimeOnReset):
			onResetDropped = true

		default:
			unknown = append(unknown, applyTime)
		}
	}

	var notes []string

	if len(unknown) > 0 {
		notes = append(notes, fmt.Sprintf("dropped %s, the proxy knows only Immediate and OnReset", strings.Join(unknown, ", ")))
	}

	if onResetDropped {
		notes = append(notes, "dropped OnReset, it needs pending")
	}

	v := observed(yamlList(supported), get)
	if len(notes) > 0 {
		v = inferred(yamlList(supported), get).withNote("%s", strings.Join(notes, "; "))
	}

	d.set("bios.apply_time.supported", v)

	var request struct {
		ApplyTime struct {
			ApplyTime string `json:"ApplyTime"`
		} `json:"@Redfish.SettingsApplyTime"`
	}

	err := patch.RequestJSON(&request)

	switch {
	case err == nil && slices.Contains(supported, request.ApplyTime.ApplyTime):
		d.set("bios.apply_time.default", observed(request.ApplyTime.ApplyTime, patch).withNote("as asked for by Operations Center"))

	case len(supported) == 1:
		d.set("bios.apply_time.default", inferred(supported[0], get).withNote("the only supported apply time"))
	}
}

func powerState(e Exchange) string {
	var system struct {
		PowerState string `json:"PowerState"`
	}

	err := e.ResponseJSON(&system)
	if err != nil {
		return ""
	}

	return system.PowerState
}

type registryEntry struct {
	AttributeName string `json:"AttributeName"`
	Type          string `json:"Type"`
	Value         []struct {
		ValueName string `json:"ValueName"`
	} `json:"Value"`
	LowerBound *int64 `json:"LowerBound"`
	UpperBound *int64 `json:"UpperBound"`
	seq        int64
}

func recordedRegistry(rec *Recording) map[string]registryEntry {
	entries := map[string]registryEntry{}

	// The registry has no fixed location. Dell serves it below the Bios resource.
	for _, e := range rec.where(func(e Exchange) bool {
		return isGET(func(string) bool { return true })(e) && strings.Contains(e.ResponseBody, "RegistryEntries")
	}) {
		var registry struct {
			RegistryEntries struct {
				Attributes []registryEntry `json:"Attributes"`
			} `json:"RegistryEntries"`
		}

		err := e.ResponseJSON(&registry)
		if err != nil {
			continue
		}

		for _, entry := range registry.RegistryEntries.Attributes {
			entry.seq = e.Sequence
			entries[entry.AttributeName] = entry
		}
	}

	return entries
}

type synthetic struct {
	attributeType profile.AttributeType
	entry         *registryEntry
	vendorNames   []string
	seqs          []int64
}

func attributeType(value any, entry *registryEntry) profile.AttributeType {
	if entry != nil {
		switch profile.AttributeType(entry.Type) {
		case profile.AttributeTypeEnumeration:
			if len(entry.Value) > 0 {
				return profile.AttributeTypeEnumeration
			}

		case profile.AttributeTypeInteger, profile.AttributeTypeBoolean:
			return profile.AttributeType(entry.Type)
		}
	}

	switch value.(type) {
	case bool:
		return profile.AttributeTypeBoolean

	case float64:
		return profile.AttributeTypeInteger
	}

	return profile.AttributeTypeString
}

const proxyAttributePrefix = "incus." // The proxy attributes map to the Incus config. They are not attributes of the BMC, so the draft gives them no synthetic attribute.

func (d *Draft) biosRegistry(rec *Recording, patches []Exchange) {
	registry := recordedRegistry(rec)
	byType := map[profile.AttributeType]*synthetic{}

	var order []profile.AttributeType

	var deferred *synthetic

	for _, patch := range patches {
		var request struct {
			Attributes map[string]any `json:"Attributes"`
		}

		err := patch.RequestJSON(&request)
		if err != nil {
			continue
		}

		for _, name := range slices.Sorted(maps.Keys(request.Attributes)) {
			if strings.HasPrefix(name, proxyAttributePrefix) {
				continue
			}

			var entry *registryEntry

			recorded, ok := registry[name]
			if ok {
				entry = &recorded
			}

			attrType := attributeType(request.Attributes[name], entry)

			if patch.DeploymentState == deferredState {
				if deferred == nil {
					deferred = &synthetic{attributeType: attrType, entry: entry}
				}

				deferred.add(name, patch, entry)

				continue
			}

			s, ok := byType[attrType]
			if !ok {
				s = &synthetic{attributeType: attrType, entry: entry}
				byType[attrType] = s
				order = append(order, attrType)
			}

			s.add(name, patch, entry)
		}
	}

	var seqs []int64

	for _, attrType := range order {
		s := byType[attrType]
		d.attributes = append(d.attributes, s.value("Draft"+string(attrType), ""))
		seqs = append(seqs, s.seqs...)
	}

	if deferred != nil {
		requirement := value{yaml: `{name: DraftRequirement, type: Enumeration, values: ["Standard", "Performance"], default: "Standard"}`, seqs: deferred.seqs, verify: true, note: "stands for the attribute the deferred ones depend on"}
		d.attributes = append(d.attributes, requirement, deferred.value("DraftDeferred", ", requires: {attribute: DraftRequirement, value: Performance}"))
		seqs = append(seqs, deferred.seqs...)

		d.biosDeferredRejected(rec)
		d.explain("no deferred attribute was refused", "bios.errors.deferred_rejected")
	} else {
		d.explain("Operations Center deferred no attribute", "bios.errors.deferred_rejected")
	}

	if len(d.attributes) > 0 {
		v := value{yaml: draftRegistryID, seqs: seqs, note: "vendor registry IDs are not copied"}
		if len(registry) == 0 {
			v = v.addNote("the attribute registry was not recorded, so the types are guessed")
		}

		d.set("bios.registry.id", v)
	}

	d.explain("Operations Center patched no vendor attribute", "bios.registry.id")
}

func (s *synthetic) add(name string, patch Exchange, entry *registryEntry) {
	if !slices.Contains(s.vendorNames, name) {
		s.vendorNames = append(s.vendorNames, name)
	}

	s.seqs = append(s.seqs, patch.Sequence)
	if entry != nil {
		s.seqs = append(s.seqs, entry.seq)
	}
}

func (s *synthetic) value(name string, extra string) value {
	fields := []string{"name: " + name, "type: " + string(s.attributeType)}

	if s.entry != nil && profile.AttributeType(s.entry.Type) == s.attributeType {
		fields = append(fields, s.registryFields()...)
	}

	v := value{
		yaml:   "{" + strings.Join(fields, ", ") + extra + "}",
		seqs:   s.seqs,
		verify: s.entry == nil || extra != "",
		note:   "vendor attributes " + strings.Join(s.vendorNames, ", "),
	}

	return v
}

func (s *synthetic) registryFields() []string {
	switch s.attributeType {
	case profile.AttributeTypeEnumeration:
		var values []string

		for _, v := range s.entry.Value {
			if !slices.Contains(values, quote(v.ValueName)) {
				values = append(values, quote(v.ValueName))
			}
		}

		return []string{"values: " + yamlList(values)}

	case profile.AttributeTypeInteger:
		lower, upper := s.entry.LowerBound, s.entry.UpperBound
		if lower == nil || *lower < 0 || upper == nil || *upper < *lower {
			return nil
		}

		return []string{"min: " + strconv.FormatInt(*lower, 10), "max: " + strconv.FormatInt(*upper, 10)}
	}

	return nil
}

func (d *Draft) biosDeferredRejected(rec *Recording) {
	for _, e := range rec.where(func(e Exchange) bool { return isBIOSPatch(e) && e.Status >= 400 }) {
		shape, ok := errorShape(e)
		if ok {
			d.set("bios.errors.deferred_rejected", observed(shape, e))

			return
		}
	}
}

func (d *Draft) secureBoot(rec *Recording) {
	post, ok := rec.first(func(e Exchange) bool {
		return e.Method == http.MethodPost && certificatesPathPattern.MatchString(e.Path()) && e.Status != 0
	})
	if ok {
		d.set("secure_boot.database_write", observed(yamlBool(post.Succeeded()), post))
		d.explain("no database write was refused", "secure_boot.database_write_error")

		shape, valid := errorShape(post)
		if valid {
			d.set("secure_boot.database_write_error", observed(shape, post))
		}
	}

	d.databaseAnswers(rec)
	d.resetKeys(rec)
	d.certificateIDs(rec)

	databaseKeys := []string{
		"secure_boot.database_write", "secure_boot.database_write_error",
		"secure_boot.database_add_response", "secure_boot.database_delete_response",
		"secure_boot.certificate_id_style", "secure_boot.certificate_id_prefix",
	}

	switch {
	case rec.Manifest.Request.SecureBootEnrollmentMedia:
		d.explain("keys enrolled from media, no database write", databaseKeys...)

	case rec.Manifest.Request.SkipSecureBootCertificates:
		d.explain("certificates skipped by the deployment request", databaseKeys...)
	}

	d.explain("Operations Center added no database entry", "secure_boot.database_add_response")
	d.explain("Operations Center deleted no database entry", "secure_boot.database_delete_response")

	d.secureBootEnable(rec)
	d.resetKeysDisables(rec)
	d.powerCycle(rec)
	d.emptyAfterPowerOn(rec)
	d.unreachable(rec)
	d.visibleAfter(rec)
}

func (d *Draft) databaseAnswers(rec *Recording) {
	post, ok := rec.first(func(e Exchange) bool {
		return e.Method == http.MethodPost && certificatesPathPattern.MatchString(e.Path()) && e.Succeeded()
	})
	if ok {
		v := inferred(quote(string(profile.DatabaseAddResponseCreated)), post).withNote("answered %d", post.Status)

		switch post.Status {
		case http.StatusCreated, http.StatusNoContent:
			v = observed(quote(strconv.Itoa(post.Status)), post)
		}

		d.set("secure_boot.database_add_response", v)
	}

	deleted, ok := rec.first(func(e Exchange) bool {
		return e.Method == http.MethodDelete && databaseEntryPathPattern.MatchString(e.Path()) && e.Succeeded()
	})
	if ok {
		d.set("secure_boot.database_delete_response", doneResponse(deleted))
	}
}

func (d *Draft) secureBootEnable(rec *Recording) {
	const key = "secure_boot.enable_requires_power_off"

	patches := rec.where(func(e Exchange) bool {
		var request struct {
			SecureBootEnable *bool `json:"SecureBootEnable"`
		}

		return e.Method == http.MethodPatch && isSecureBoot(e.Path()) && e.Status != 0 &&
			e.RequestJSON(&request) == nil && request.SecureBootEnable != nil
	})

	var refused []Exchange

	for _, patch := range patches {
		system, ok := rec.lastBefore(patch, isGET(isSystem))
		if !ok || powerState(system) != "On" {
			continue
		}

		if patch.Succeeded() {
			d.set(key, observed("false", system, patch))

			return
		}

		if !profile.IsNotSettledMessageID(patch.MessageID()) {
			refused = append(refused, system, patch)
		}
	}

	if len(refused) > 0 {
		d.set(key, inferred("true", refused...).withNote("refused while the server was on, %s", refused[1].MessageID()))

		return
	}

	if len(patches) > 0 {
		d.explain("changed only while the server was off", key)

		return
	}

	var secureBoot struct {
		SecureBootEnable bool `json:"SecureBootEnable"`
	}

	_, enabled := rec.first(func(e Exchange) bool {
		return isGET(isSecureBoot)(e) && e.ResponseJSON(&secureBoot) == nil && secureBoot.SecureBootEnable
	})
	if enabled {
		d.explain("secure boot already enabled", key)

		return
	}

	d.explain("Operations Center did not change SecureBootEnable", key)
}

func (d *Draft) resetKeys(rec *Recording) {
	var secureBoot struct {
		Actions struct {
			ResetKeys struct {
				Target          string   `json:"target"`
				AllowableValues []string `json:"ResetKeysType@Redfish.AllowableValues"`
				ActionInfo      string   `json:"@Redfish.ActionInfo"`
			} `json:"#SecureBoot.ResetKeys"`
		} `json:"Actions"`
	}

	get, ok := rec.first(func(e Exchange) bool { return isGET(isSecureBoot)(e) && e.ResponseJSON(&secureBoot) == nil })
	if !ok {
		return
	}

	action := secureBoot.Actions.ResetKeys
	d.set("secure_boot.reset_keys.supported", observed(yamlBool(action.Target != ""), get))

	var types []string

	for _, resetKeysType := range action.AllowableValues {
		if resetKeysType == string(profile.ResetKeysTypeDeleteAllKeys) || resetKeysType == string(profile.ResetKeysTypeDeletePK) {
			types = append(types, resetKeysType)
		}
	}

	if len(types) > 0 {
		v := observed(yamlList(types), get)
		if len(types) < len(action.AllowableValues) {
			v = v.withNote("published %s", strings.Join(action.AllowableValues, ", "))
		}

		d.set("secure_boot.reset_keys.types", v)
	}

	posts := rec.where(func(e Exchange) bool {
		return e.Method == http.MethodPost && strings.HasSuffix(e.Path(), "/actions/secureboot.resetkeys") && e.Succeeded()
	})
	if len(posts) == 0 {
		d.explain("Operations Center sent no ResetKeys", "secure_boot.reset_keys.response", "secure_boot.reset_keys.applies")

		return
	}

	d.set("secure_boot.reset_keys.response", response(posts[0]))

	// A profile with applies on_reset needs supported.
	if action.Target != "" {
		d.resetKeysApplies(rec, posts[0])
	}

	if len(action.AllowableValues) == 0 {
		d.usedResetKeysTypes(posts, action.ActionInfo != "")
	}
}

func (d *Draft) resetKeysApplies(rec *Recording, post Exchange) {
	const key = "secure_boot.reset_keys.applies"

	var secureBoot struct {
		SecureBootMode string `json:"SecureBootMode"`
	}

	get, ok := rec.firstAfter(post, func(e Exchange) bool { return isGET(isSecureBoot)(e) && e.ResponseJSON(&secureBoot) == nil })
	if ok {
		_, poweredOn := rec.firstAfter(post, func(e Exchange) bool {
			return e.Sequence < get.Sequence && isResetPost(e) && e.Succeeded() && powersOn(e)
		})

		switch {
		case secureBoot.SecureBootMode == "UserMode":
			d.set(key, observed(string(profile.ResetKeysAppliesOnReset), post, get))

			return

		case secureBoot.SecureBootMode == "SetupMode" && !poweredOn:
			d.set(key, observed(string(profile.ResetKeysAppliesImmediately), post, get))

			return
		}
	}

	id := post.MessageID()
	for _, suffix := range []string{".ResetRequired", ".RebootRequired", ".SystemResetRequired"} {
		if strings.HasSuffix(id, suffix) {
			d.set(key, inferred(string(profile.ResetKeysAppliesOnReset), post).withNote("%s", id))

			return
		}
	}

	d.explain("no read of SecureBoot shows when the reset takes effect", key)
}

func powersOn(e Exchange) bool {
	switch resetType(e) {
	case profile.ResetTypeOn, profile.ResetTypeForceOn, profile.ResetTypeGracefulRestart, profile.ResetTypeForceRestart:
		return true
	}

	return false
}

func (d *Draft) usedResetKeysTypes(posts []Exchange, actionInfo bool) {
	var types []string

	for _, post := range posts {
		var request struct {
			ResetKeysType string `json:"ResetKeysType"`
		}

		err := post.RequestJSON(&request)
		if err != nil || slices.Contains(types, request.ResetKeysType) {
			continue
		}

		if request.ResetKeysType == string(profile.ResetKeysTypeDeleteAllKeys) || request.ResetKeysType == string(profile.ResetKeysTypeDeletePK) {
			types = append(types, request.ResetKeysType)
		}
	}

	if len(types) == 0 {
		return
	}

	note := "accepted by the BMC, no allowable values published"
	if actionInfo {
		note = "accepted by the BMC, allowable values published through @Redfish.ActionInfo, not recorded"
	}

	d.set("secure_boot.reset_keys.types", inferred(yamlList(types), posts...).withNote("%s", note))
}

func numberedPerDatabase(reads []Exchange) bool {
	// Later reads do not count, because a reset of the keys restarts the count.
	owner := map[string]string{}
	read := map[string]bool{}

	for _, e := range reads {
		if read[e.Path()] {
			continue
		}

		read[e.Path()] = true

		var collection struct {
			Members []struct {
				ODataID string `json:"@odata.id"`
			} `json:"Members"`
		}

		_ = e.ResponseJSON(&collection)

		for _, m := range collection.Members {
			number := sequentialIDPattern.FindStringSubmatch(path.Base(m.ODataID))[2]

			o, ok := owner[number]
			if ok && o != e.Path() {
				return true
			}

			owner[number] = e.Path()
		}
	}

	return false
}

func (d *Draft) certificateIDs(rec *Recording) {
	type member struct{ id, collection string }

	var seqs []Exchange

	var members []member

	for _, e := range rec.where(isGET(certificatesPathPattern.MatchString)) {
		var collection struct {
			Members []struct {
				ODataID string `json:"@odata.id"`
			} `json:"Members"`
		}

		err := e.ResponseJSON(&collection)
		if err != nil || len(collection.Members) == 0 {
			continue
		}

		seqs = append(seqs, e)
		for _, m := range collection.Members {
			members = append(members, member{id: path.Base(m.ODataID), collection: e.Path()})
		}
	}

	if len(members) == 0 {
		return
	}

	prefix := ""

	for i, m := range members {
		match := sequentialIDPattern.FindStringSubmatch(m.id)
		if match == nil || (i > 0 && match[1] != prefix) {
			d.set("secure_boot.certificate_id_style", observed(string(profile.CertificateIDStyleHash), seqs...))

			return
		}

		prefix = match[1]
	}

	style := observed(string(profile.CertificateIDStyleSequential), seqs...)
	if numberedPerDatabase(seqs) {
		style = style.withNote("numbered per database, the proxy numbers all databases with one counter")
	}

	d.set("secure_boot.certificate_id_style", style)
	d.set("secure_boot.certificate_id_prefix", observed(quote(prefix), seqs...))
}

func (d *Draft) responses(rec *Recording) {
	patch, ok := rec.first(func(e Exchange) bool {
		p := e.Path()

		return e.Method == http.MethodPatch && e.Succeeded() && (isSystem(p) || isSecureBoot(p) || virtualMediaPathPattern.MatchString(p))
	})
	if !ok {
		d.explain("Operations Center sent no PATCH of Systems, SecureBoot or VirtualMedia", "responses.patch")

		return
	}

	d.set("responses.patch", patchResponse(patch))
}

func (d *Draft) virtualMedia(rec *Recording) {
	insert, ok := rec.first(func(e Exchange) bool { return e.Succeeded() && insertKind(e) != "" })
	d.mediaLocations(rec, insert, ok)
	d.mediaTypes(rec, insert, ok)
	d.insertActionInfo(rec)

	if ok {
		kind := insertKind(insert)
		d.set("virtual_media.insert", refusedFirst(rec, insert, observed(string(kind), insert)))
		d.refusedParameters(rec, insert)

		switch kind {
		case profile.MediaInsertOEM:
			d.set("virtual_media.insert_response", response(insert))

			action := oemAction(insert)
			if profile.IsOEMName(action) {
				d.set("virtual_media.oem_action", observed(action, insert))
			}

		case profile.MediaInsertStandard:
			d.set("virtual_media.insert_response", response(insert))

		case profile.MediaInsertPatch:
			v := d.values["virtual_media.insert_response"]
			v.fixed, v.note = true, fmt.Sprintf("not used with insert patch, the BMC answered %d", insert.Status)
			d.set("virtual_media.insert_response", v)
		}

		if kind != profile.MediaInsertOEM {
			v := d.values["virtual_media.oem_action"]
			v.fixed, v.note = true, "not used with insert "+string(kind)
			d.set("virtual_media.oem_action", v)
		}

		if kind != profile.MediaInsertStandard {
			v := d.values["virtual_media.action_info"]
			v.fixed, v.note = true, "not used with insert "+string(kind)
			d.set("virtual_media.action_info", v)
		}
	}

	d.explain("Operations Center inserted no media", "virtual_media.refused_parameters.names", "virtual_media.refused_parameters.error")

	d.transferMethod(rec)
	d.bootOverrideOnce(rec)
	d.bootOverrideHdd(rec)
}

func (d *Draft) insertActionInfo(rec *Recording) {
	// Without an ActionInfo, Operations Center sends MediaType, which some BMCs refuse.
	const key = "virtual_media.action_info"

	var media struct {
		Actions struct {
			InsertMedia *struct {
				ActionInfo string `json:"@Redfish.ActionInfo"`
			} `json:"#VirtualMedia.InsertMedia"`
		} `json:"Actions"`
	}

	get, ok := rec.first(func(e Exchange) bool {
		media.Actions.InsertMedia = nil

		return isGET(virtualMediaPathPattern.MatchString)(e) && e.ResponseJSON(&media) == nil && media.Actions.InsertMedia != nil
	})
	if !ok {
		d.explain("no read of a virtual media device shows the InsertMedia action", key)

		return
	}

	d.set(key, observed(yamlBool(media.Actions.InsertMedia.ActionInfo != ""), get))
}

func refusedFirst(rec *Recording, insert Exchange, v value) value {
	refused, dropped, ok := refusedTry(rec, insert)
	if !ok {
		return v
	}

	v.seqs = append(v.seqs, refused.Sequence)

	if len(dropped) == 0 {
		return v.addNote("the BMC refused a first try, %s", refused.MessageID())
	}

	return v
}

func refusedTry(rec *Recording, insert Exchange) (Exchange, []string, bool) {
	refused, ok := rec.lastBefore(insert, func(e Exchange) bool {
		return e.Method == insert.Method && e.Path() == insert.Path() && e.Status >= http.StatusBadRequest
	})
	if !ok {
		return Exchange{}, nil, false
	}

	accepted := requestKeys(insert)

	var dropped []string

	for _, key := range requestKeys(refused) {
		if !slices.Contains(accepted, key) {
			dropped = append(dropped, key)
		}
	}

	return refused, dropped, true
}

func (d *Draft) refusedParameters(rec *Recording, insert Exchange) {
	kind := insertKind(insert)
	if kind != profile.MediaInsertStandard {
		for _, key := range []string{"virtual_media.refused_parameters.names", "virtual_media.refused_parameters.error"} {
			v := d.values[key]
			v.fixed, v.note = true, "not used with insert "+string(kind)
			d.set(key, v)
		}

		return
	}

	refused, dropped, ok := refusedTry(rec, insert)
	if !ok || len(dropped) == 0 {
		d.set("virtual_media.refused_parameters.names", observed("[]", insert).withNote("the first insert was accepted"))
		d.explain("no parameter was refused", "virtual_media.refused_parameters.error")

		return
	}

	d.set("virtual_media.refused_parameters.names", observed(yamlList(dropped), refused, insert))

	shape, ok := errorShape(refused)
	if ok {
		d.set("virtual_media.refused_parameters.error", observed(shape, refused))
	}
}

func requestKeys(e Exchange) []string {
	var request map[string]any

	err := e.RequestJSON(&request)
	if err != nil {
		return nil
	}

	return slices.Sorted(maps.Keys(request))
}

func (d *Draft) bootOverrideOnce(rec *Recording) {
	const key = "virtual_media.boot_override_once"

	var system struct {
		Boot struct {
			AllowableValues []string `json:"BootSourceOverrideEnabled@Redfish.AllowableValues"`
		} `json:"Boot"`
	}

	get, ok := rec.first(func(e Exchange) bool {
		return isGET(isSystem)(e) && e.ResponseJSON(&system) == nil && len(system.Boot.AllowableValues) > 0
	})
	if ok {
		v := observed(yamlBool(slices.Contains(system.Boot.AllowableValues, "Once")), get)
		if !slices.Contains(system.Boot.AllowableValues, "Continuous") {
			v = v.withNote("published %s", strings.Join(system.Boot.AllowableValues, ", "))
		}

		d.set(key, v)

		return
	}

	patch, ok := rec.first(func(e Exchange) bool {
		var request struct {
			Boot struct {
				BootSourceOverrideEnabled string `json:"BootSourceOverrideEnabled"`
			} `json:"Boot"`
		}

		return e.Method == http.MethodPatch && isSystem(e.Path()) && e.Succeeded() &&
			e.RequestJSON(&request) == nil && request.Boot.BootSourceOverrideEnabled == "Once"
	})
	if ok {
		d.set(key, observed("true", patch).withNote("accepted in a PATCH, no allowable values published"))

		return
	}

	d.explain("no allowable values published, no PATCH with Once", key)
}

func (d *Draft) bootOverrideHdd(rec *Recording) {
	const key = "virtual_media.boot_override_hdd"

	var system struct {
		Boot struct {
			AllowableValues []string `json:"BootSourceOverrideTarget@Redfish.AllowableValues"`
		} `json:"Boot"`
	}

	get, ok := rec.first(func(e Exchange) bool {
		return isGET(isSystem)(e) && e.ResponseJSON(&system) == nil && len(system.Boot.AllowableValues) > 0
	})
	if ok {
		d.set(key, observed(yamlBool(slices.Contains(system.Boot.AllowableValues, "Hdd")), get))

		return
	}

	patch, ok := rec.first(func(e Exchange) bool {
		var request struct {
			Boot struct {
				BootSourceOverrideTarget string `json:"BootSourceOverrideTarget"`
			} `json:"Boot"`
		}

		return e.Method == http.MethodPatch && isSystem(e.Path()) && e.Succeeded() &&
			e.RequestJSON(&request) == nil && request.Boot.BootSourceOverrideTarget == "Hdd"
	})
	if ok {
		d.set(key, observed("true", patch).withNote("accepted in a PATCH, no allowable targets published"))

		return
	}

	d.explain("no allowable targets published, no PATCH with Hdd", key)
}

func (d *Draft) transferMethod(rec *Recording) {
	var media struct {
		Inserted       bool   `json:"Inserted"`
		TransferMethod string `json:"TransferMethod"`
	}

	e, ok := rec.first(func(e Exchange) bool {
		return e.Succeeded() && virtualMediaPathPattern.MatchString(e.Path()) &&
			e.ResponseJSON(&media) == nil && media.Inserted
	})
	if !ok {
		return
	}

	if media.TransferMethod == "" {
		d.explain("the BMC reports no TransferMethod", "virtual_media.delivery")

		return
	}

	delivery := profile.DeliveryFullFetch
	if media.TransferMethod == "Stream" {
		delivery = profile.DeliveryStream
	}

	d.set("virtual_media.delivery", inferred(string(delivery), e).withNote("BMC reports TransferMethod %s", media.TransferMethod))
}

func insertKind(e Exchange) profile.MediaInsert {
	p := e.Path()

	var request struct {
		Image *string `json:"Image"`
	}

	if e.RequestJSON(&request) != nil || request.Image == nil || !strings.Contains(p, "/virtualmedia/") {
		return ""
	}

	switch {
	case e.Method == http.MethodPost && strings.HasSuffix(p, "/actions/virtualmedia.insertmedia"):
		return profile.MediaInsertStandard

	case e.Method == http.MethodPost && strings.Contains(p, "/actions/"):
		return profile.MediaInsertOEM

	case e.Method == http.MethodPatch && virtualMediaPathPattern.MatchString(p):
		return profile.MediaInsertPatch
	}

	return ""
}

func oemAction(e Exchange) string {
	u, err := url.Parse(e.URL)
	if err != nil {
		return ""
	}

	base := path.Base(u.Path)

	return base[strings.LastIndex(base, ".")+1:]
}

func (d *Draft) power(rec *Recording) {
	var system struct {
		Actions struct {
			Reset struct {
				AllowableValues []string `json:"ResetType@Redfish.AllowableValues"`
			} `json:"#ComputerSystem.Reset"`
		} `json:"Actions"`
	}

	get, ok := rec.first(func(e Exchange) bool {
		return isGET(isSystem)(e) && e.ResponseJSON(&system) == nil && len(system.Actions.Reset.AllowableValues) > 0
	})
	if ok {
		d.resetTypes(get, system.Actions.Reset.AllowableValues)
	}

	post, ok := rec.first(func(e Exchange) bool { return isResetPost(e) && e.Succeeded() })
	if ok {
		d.set("power.response", response(post))
	}

	d.redundantResets(rec)
	d.busyReads(rec)
	d.notSettled(rec)
	d.powerDelay(rec)
	d.postDuration(rec)
}

var busyResources = []struct {
	resource profile.BusyResource
	match    func(string) bool
}{
	{profile.BusyResourceSystem, isSystem},
	{profile.BusyResourceBios, isBIOS},
	{profile.BusyResourceSecureBoot, isSecureBoot},
}

func isTransient(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}

	return false
}

func (d *Draft) busyReads(rec *Recording) {
	// The failures are the longest run of refused reads of one request that a successful retry ends.
	var resources []string

	var evidence []Exchange

	var first *Exchange

	failures, unended := 0, 0

	for _, busy := range busyResources {
		run := 0
		seen := false

		for _, e := range rec.where(func(e Exchange) bool { return e.Method == http.MethodGet && busy.match(e.Path()) }) {
			// A new request starts a new run, a retry of it has an attempt above 0.
			if e.Attempt == 0 {
				unended = max(unended, run)
				run = 0
			}

			switch {
			case isTransient(e.Status):
				if first == nil || e.Sequence < first.Sequence {
					first = &e
				}

				run++

			case e.Succeeded() && run > 0:
				failures = max(failures, run)
				evidence = append(evidence, e)
				seen = true
				run = 0

			default:
				unended = max(unended, run)
				run = 0
			}
		}

		unended = max(unended, run)

		if seen {
			resources = append(resources, string(busy.resource))
		}
	}

	if len(resources) == 0 {
		d.explain("no read was refused until a retry succeeded", "power.busy_reads.resources", "power.busy_reads.failures", "power.busy_reads.error")

		return
	}

	d.set("power.busy_reads.resources", observed(yamlList(resources), evidence...))

	v := observed(strconv.Itoa(failures), evidence...)
	if unended > failures {
		v = v.withNote("a run of %d refused reads failed the read", unended)
	}

	d.set("power.busy_reads.failures", v)

	shape, ok := errorShape(*first)
	if ok {
		d.set("power.busy_reads.error", observed(shape, *first))
	}
}

var redundantResetKeys = map[string]string{
	"Off": "power.redundant_reset_errors.off",
	"On":  "power.redundant_reset_errors.on",
}

func (d *Draft) redundantResets(rec *Recording) {
	// An accepted reset gives null, a refused one its error shape.
	for _, e := range rec.where(isResetPost) {
		target := targetPowerState(e)

		key, ok := redundantResetKeys[target]
		if !ok || e.Status == 0 || len(d.values[key].seqs) > 0 {
			continue
		}

		system, ok := rec.lastBefore(e, isGET(isSystem))
		if !ok || powerState(system) != target {
			continue
		}

		if e.Succeeded() {
			d.set(key, observed("null", system, e).withNote("accepted %s while %s", resetType(e), target))

			continue
		}

		shape, ok := errorShape(e)
		if ok {
			d.set(key, observed(shape, system, e).withNote("refused %s while %s", resetType(e), target))
		}
	}

	d.explain("Operations Center sent no reset to the current power state", slices.Sorted(maps.Values(redundantResetKeys))...)
}

func (d *Draft) resetTypes(get Exchange, published []string) {
	known := []profile.ResetType{
		profile.ResetTypeOn, profile.ResetTypeForceOn, profile.ResetTypeGracefulShutdown,
		profile.ResetTypeForceOff, profile.ResetTypeGracefulRestart, profile.ResetTypeForceRestart,
	}

	var types []string

	for _, resetType := range published {
		if slices.Contains(known, profile.ResetType(resetType)) {
			types = append(types, resetType)
		}
	}

	if len(types) == 0 {
		return
	}

	v := observed(yamlList(types), get)
	if len(types) < len(published) {
		v = v.withNote("published %s", strings.Join(published, ", "))
	}

	d.set("power.reset_types", v)
}

func (d *Draft) notSettled(rec *Recording) {
	isPowerOn := func(e Exchange) bool {
		return isResetPost(e) && e.Succeeded() && targetPowerState(e) == "On"
	}

	var window time.Duration

	var evidence []Exchange

	var refusal Exchange

	for _, e := range rec.where(func(e Exchange) bool { return e.Status >= 400 && profile.IsNotSettledMessageID(e.MessageID()) }) {
		powerOn, ok := rec.lastBefore(e, isPowerOn)
		if !ok {
			continue
		}

		window = max(window, e.Timestamp.Sub(powerOn.Timestamp))
		evidence = append(evidence, powerOn, e)
		refusal = e
	}

	if len(evidence) == 0 {
		d.explain("no write was refused after a power on", "power.not_settled_window", "power.not_settled_error")

		return
	}

	seconds := time.Duration(math.Ceil(window.Seconds())) * time.Second
	d.set("power.not_settled_window", inferred(seconds.String(), evidence...).withNote("time to the last refusal, a lower bound"))

	shape, ok := errorShape(refusal)
	if ok {
		d.set("power.not_settled_error", observed(shape, refusal))
	}
}

func resetType(e Exchange) profile.ResetType {
	var request struct {
		ResetType profile.ResetType `json:"ResetType"`
	}

	err := e.RequestJSON(&request)
	if err != nil {
		return ""
	}

	return request.ResetType
}

func targetPowerState(e Exchange) string {
	// The state is empty for a reset that keeps the power state or that waits for the operating system.
	switch resetType(e) {
	case profile.ResetTypeOn, profile.ResetTypeForceOn:
		return "On"

	case profile.ResetTypeForceOff:
		return "Off"
	}

	return ""
}

func bootProgress(e Exchange) string {
	var system struct {
		BootProgress struct {
			LastState string `json:"LastState"`
		} `json:"BootProgress"`
	}

	err := e.ResponseJSON(&system)
	if err != nil {
		return ""
	}

	return system.BootProgress.LastState
}

// The BootProgress states, that tell the POST ended.
var postEndedStates = []string{"OSBootStarted", "OSRunning", "SetupEntered"}

func (d *Draft) postDuration(rec *Recording) {
	// The POST of a reset lasts at least until the last poll, that still shows a POST state.
	// The first polls after a restart can still show the operating system from before the reset, so they do not end the POST.
	var shortest time.Duration

	var evidence []Exchange

	for _, post := range rec.where(func(e Exchange) bool { return isResetPost(e) && e.Succeeded() && powersOn(e) }) {
		var lastPOST *Exchange

		for _, e := range rec.Exchanges {
			if e.Sequence <= post.Sequence || !isGET(isSystem)(e) && !isResetPost(e) {
				continue
			}

			if isResetPost(e) {
				break
			}

			state := bootProgress(e)
			if slices.Contains(postEndedStates, state) && lastPOST != nil {
				elapsed := lastPOST.Timestamp.Sub(post.Timestamp)
				if len(evidence) == 0 || elapsed < shortest {
					shortest = elapsed
				}

				evidence = append(evidence, post, *lastPOST, e)

				break
			}

			if state != "" && state != "None" && !slices.Contains(postEndedStates, state) {
				lastPOST = &e
			}
		}
	}

	if len(evidence) == 0 {
		d.explain("no poll showed BootProgress through a POST", "power.post_duration")

		return
	}

	v := inferred(shortest.Truncate(time.Second).String(), evidence...).withNote("time to the last poll in the POST, a lower bound")
	if shortest > profile.MaxPostDuration {
		v = inferred(profile.MaxPostDuration.Truncate(time.Second).String(), evidence...).
			withNote("the POST lasted at least %s, QEMU waits at most %s", shortest.Truncate(time.Second), profile.MaxPostDuration)
	}

	d.set("power.post_duration", v)
}

type delayBounds struct {
	lower, upper time.Duration
}

func (d *Draft) powerDelay(rec *Recording) {
	// The polls of Operations Center give the bounds: the last poll with the old state and the first poll with the new one.
	// The bounds intersect per power state, because a power on can take longer than a power off.
	bounds := map[string]*delayBounds{}

	var evidence []Exchange

	var transitional []string

	for _, post := range rec.where(func(e Exchange) bool { return isResetPost(e) && e.Succeeded() }) {
		target := targetPowerState(post)

		before, ok := rec.lastBefore(post, isGET(isSystem))
		if target == "" || !ok || powerState(before) == target {
			continue
		}

		var lower time.Duration

		for _, e := range rec.Exchanges {
			if e.Sequence <= post.Sequence || !isGET(isSystem)(e) {
				continue
			}

			elapsed := e.Timestamp.Sub(post.Timestamp)

			state := powerState(e)
			if state == target {
				b, ok := bounds[target]
				if !ok {
					b = &delayBounds{upper: elapsed}
					bounds[target] = b
				}

				b.lower, b.upper = max(b.lower, lower), min(b.upper, elapsed)
				evidence = append(evidence, post, e)

				break
			}

			lower = max(lower, elapsed)

			if state != "" && state != powerState(before) && !slices.Contains(transitional, state) {
				transitional = append(transitional, state)
			}
		}
	}

	if len(evidence) == 0 {
		return
	}

	// Each power state gets its lower bound, the last poll that still showed the old state, unless it exceeds the upper bound.
	delays := map[string]time.Duration{}

	var ranges, unseen []string

	differs := false

	for _, target := range []string{"On", "Off"} {
		b, ok := bounds[target]
		if !ok {
			unseen = append(unseen, target)

			continue
		}

		b.lower = b.lower.Truncate(time.Second)
		b.upper = time.Duration(math.Ceil(b.upper.Seconds())) * time.Second
		delays[target] = min(b.lower, b.upper)
		differs = differs || b.lower > b.upper
		ranges = append(ranges, fmt.Sprintf("%s %s to %s", target, b.lower, b.upper))
	}

	v := inferred(fmt.Sprintf("{on: %s, off: %s}", delays["On"], delays["Off"]), evidence...).
		withNote("the power state became %s after the reset, bounded by the polls", strings.Join(ranges, " and "))

	if differs {
		v = v.addNote("the delay differs between resets")
	}

	if len(unseen) > 0 {
		v = v.addNote("no reset to %s was polled", strings.Join(unseen, ", "))
	}

	if len(transitional) > 0 {
		v = v.addNote("the BMC reported %s in between", strings.Join(transitional, ", "))
	}

	d.set("power.delay", v)
}
