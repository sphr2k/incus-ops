package observer

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

type invalidations struct {
	keys map[Key]struct{}
	full bool
}

func (c *Controller) addEvent(dirty *invalidations, event api.Event) error {
	keys, full := c.route(event)
	dirty.full = dirty.full || full
	if dirty.full {
		clear(dirty.keys)
		return nil
	}
	for _, key := range keys {
		dirty.keys[key] = struct{}{}
	}
	if len(dirty.keys) > c.queueSize {
		return errDirtyOverflow
	}
	return nil
}

func (c *Controller) route(event api.Event) ([]Key, bool) {
	if event.Type != api.EventTypeLifecycle || (event.Project != "" && event.Project != c.project) {
		return nil, false
	}
	var lifecycle api.EventLifecycle
	if err := json.Unmarshal(event.Metadata, &lifecycle); err != nil || lifecycle.Action == "" {
		return nil, true
	}

	// File reads are reported as lifecycle events in Incus 7.7. They do
	// not change native inventory. In particular, verifying a launch
	// contract must not invalidate the read authority for its own start.
	switch lifecycle.Action {
	case api.EventLifecycleInstanceFileRetrieved, api.EventLifecycleStorageVolumeFileRetrieved:
		return nil, false
	}

	source, err := url.Parse(lifecycle.Source)
	if err != nil || source.IsAbs() || source.Host != "" || source.Fragment != "" {
		return nil, true
	}
	query, err := url.ParseQuery(source.RawQuery)
	if err != nil || len(query["project"]) > 1 {
		return nil, true
	}
	sourceProject := query.Get("project")
	for _, reported := range []string{sourceProject, lifecycle.Project} {
		if reported != "" && reported != c.project {
			return nil, true
		}
	}
	parts := strings.Split(source.Path, "/")
	if len(parts) < 3 || parts[0] != "" || parts[1] != "1.0" {
		return nil, true
	}

	scope := Scope{Project: c.project}
	switch parts[2] {
	case "instances", "containers", "virtual-machines":
		scope.Kind = InstanceType
	case "profiles":
		scope.Kind = ProfileType
	case "networks":
		scope.Kind = NetworkType
	case "storage-pools":
		if len(parts) >= 6 && parts[4] == "volumes" && parts[5] != "custom" {
			return nil, false
		}
		if len(parts) < 7 || parts[4] != "volumes" || !validSegment(parts[3]) {
			return nil, true
		}
		scope.Kind, scope.Pool = VolumeType, parts[3]
		parts = parts[3:]
	case "images", "image-aliases", "certificates", "operations", "storage-buckets", "warnings":
		return nil, false
	default:
		// Project features, cluster topology and unfamiliar events may affect
		// what an inventory can authoritatively represent.
		return nil, true
	}
	if !c.kinds[scope] {
		return nil, false
	}
	if c.members != nil && (scope.Kind == InstanceType || scope.Kind == VolumeType) {
		id, enrolled := c.members[event.Location]
		switch {
		case enrolled:
			scope.Member = id
		case scope.Kind == VolumeType && validSegment(event.Location):
			// Volume names are per member: one on an unenrolled member is
			// outside coverage. An instance there still claims its name.
			return nil, false
		default:
			// The location is the only member evidence in an event. Without
			// it the event cannot be attributed, so the inventory is reread.
			return nil, true
		}
	}
	if len(parts) < 4 || !validSegment(parts[3]) {
		return nil, true
	}
	// The outer project and the native source URL are the only project
	// evidence available for several volume events on Incus 7.7.
	if event.Project == "" && sourceProject == "" && c.project != api.ProjectDefaultName {
		return nil, true
	}
	key := Key{scope, parts[3]}
	if len(parts) == 4 && !knownObjectAction(lifecycle.Action) {
		return nil, true
	}
	if !strings.HasSuffix(lifecycle.Action, "-renamed") {
		return []Key{key}, false
	}
	if len(parts) > 4 {
		// A snapshot or backup rename does not rename its parent.
		return []Key{key}, false
	}
	old, ok := lifecycle.Context["old_name"].(string)
	if !ok || !validSegment(old) || old == key.Name {
		return nil, true
	}
	return []Key{key, {scope, old}}, false
}

func knownObjectAction(action string) bool {
	switch action {
	case api.EventLifecycleInstanceCreated, api.EventLifecycleInstanceUpdated, api.EventLifecycleInstanceDeleted,
		api.EventLifecycleInstanceRenamed, api.EventLifecycleInstanceStarted, api.EventLifecycleInstanceStopped,
		api.EventLifecycleInstanceRestarted, api.EventLifecycleInstanceRestored, api.EventLifecycleInstancePaused,
		api.EventLifecycleInstanceResumed, api.EventLifecycleInstanceShutdown, api.EventLifecycleInstanceReady,
		api.EventLifecycleInstanceAgentStarted, api.EventLifecycleInstanceAgentStopped,
		api.EventLifecycleInstanceFilePushed, api.EventLifecycleInstanceFileDeleted,
		api.EventLifecycleProfileCreated, api.EventLifecycleProfileUpdated, api.EventLifecycleProfileDeleted, api.EventLifecycleProfileRenamed,
		api.EventLifecycleNetworkCreated, api.EventLifecycleNetworkUpdated, api.EventLifecycleNetworkDeleted, api.EventLifecycleNetworkRenamed,
		api.EventLifecycleStorageVolumeCreated, api.EventLifecycleStorageVolumeUpdated, api.EventLifecycleStorageVolumeDeleted, api.EventLifecycleStorageVolumeRenamed,
		api.EventLifecycleStorageVolumeFilePushed, api.EventLifecycleStorageVolumeFileDeleted:
		return true
	default:
		return false
	}
}
