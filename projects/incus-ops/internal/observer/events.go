package observer

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

// invalidations collects what events made stale: single keys, whole member
// lists (indices into Controller.lists) or everything.
type invalidations struct {
	keys  map[Key]struct{}
	lists map[int]struct{}
	// names are instances named by events of a reread instance list. Their
	// network observations alone are stale: instance names are project-wide,
	// so the name identifies the instance even where the event's member
	// does not.
	names map[string]struct{}
	// anonymous is set when a reread instance list was caused by an event
	// that names no instance.
	anonymous bool
	full      bool
}

func (d invalidations) empty() bool { return len(d.keys) == 0 && len(d.lists) == 0 }

func (c *Controller) addEvent(dirty *invalidations, event api.Event) error {
	keys, lists, full := c.route(event)
	if c.members != nil && len(lists) != 0 {
		if name, ok := c.instanceEventName(event); ok && name == "" {
			// A volume event: no instance network is affected.
		} else if ok {
			if dirty.names == nil {
				dirty.names = make(map[string]struct{})
			}
			dirty.names[name] = struct{}{}
		} else {
			dirty.anonymous = true
		}
	}
	dirty.full = dirty.full || full
	if dirty.full {
		clear(dirty.keys)
		clear(dirty.lists)
		return nil
	}
	for _, key := range keys {
		dirty.keys[key] = struct{}{}
	}
	for _, list := range lists {
		if dirty.lists == nil {
			dirty.lists = make(map[int]struct{})
		}
		dirty.lists[list] = struct{}{}
	}
	if len(dirty.keys)+len(dirty.lists) > c.queueSize {
		return errDirtyOverflow
	}
	return nil
}

// instanceEventName returns the instance an instance lifecycle event names.
func (c *Controller) instanceEventName(event api.Event) (string, bool) {
	var lifecycle api.EventLifecycle
	if err := json.Unmarshal(event.Metadata, &lifecycle); err != nil {
		return "", false
	}
	source, err := url.Parse(lifecycle.Source)
	if err != nil {
		return "", false
	}
	parts := strings.Split(source.Path, "/")
	if len(parts) < 4 || parts[1] != "1.0" {
		return "", false
	}
	switch parts[2] {
	case "instances", "containers", "virtual-machines":
	default:
		// Volume events reread a volume list and leave networks alone.
		return "", true
	}
	if !validSegment(parts[3]) || strings.HasSuffix(lifecycle.Action, "-renamed") {
		return "", false
	}
	return parts[3], true
}

func (c *Controller) route(event api.Event) ([]Key, []int, bool) {
	if event.Type != api.EventTypeLifecycle || (event.Project != "" && event.Project != c.project) {
		return nil, nil, false
	}
	var lifecycle api.EventLifecycle
	if err := json.Unmarshal(event.Metadata, &lifecycle); err != nil || lifecycle.Action == "" {
		return nil, nil, true
	}

	// File reads are reported as lifecycle events in Incus 7.7. They do
	// not change native inventory. In particular, verifying a launch
	// contract must not invalidate the read authority for its own start.
	switch lifecycle.Action {
	case api.EventLifecycleInstanceFileRetrieved, api.EventLifecycleStorageVolumeFileRetrieved:
		return nil, nil, false
	}

	source, err := url.Parse(lifecycle.Source)
	if err != nil || source.IsAbs() || source.Host != "" || source.Fragment != "" {
		return nil, nil, true
	}
	query, err := url.ParseQuery(source.RawQuery)
	if err != nil || len(query["project"]) > 1 {
		return nil, nil, true
	}
	sourceProject := query.Get("project")
	for _, reported := range []string{sourceProject, lifecycle.Project} {
		if reported != "" && reported != c.project {
			return nil, nil, true
		}
	}
	parts := strings.Split(source.Path, "/")
	if len(parts) < 3 || parts[0] != "" || parts[1] != "1.0" {
		return nil, nil, true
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
			return nil, nil, false
		}
		if len(parts) < 7 || parts[4] != "volumes" || !validSegment(parts[3]) {
			return nil, nil, true
		}
		scope.Kind, scope.Pool = VolumeType, parts[3]
		parts = parts[3:]
	case "images", "image-aliases", "certificates", "operations", "storage-buckets", "warnings":
		return nil, nil, false
	default:
		// Project features, cluster topology and unfamiliar events may affect
		// what an inventory can authoritatively represent.
		return nil, nil, true
	}
	if !c.kinds[scope] {
		return nil, nil, false
	}
	if c.members != nil && (scope.Kind == InstanceType || scope.Kind == VolumeType) {
		// An event's location does not prove where an instance is: a move
		// or a request forwarded by another member can name either side.
		// So the event only marks the kind and pool for a reread. The
		// project-wide list through the endpoint attributes every entry by
		// its own location, follows moves, and never waits on a member.
		if _, enrolled := c.members[event.Location]; !enrolled && scope.Kind == VolumeType && validSegment(event.Location) {
			// Volume names are per member: one on an unenrolled member is
			// outside coverage. An instance there still claims its name.
			return nil, nil, false
		}
		return nil, []int{c.memberLists[scope]}, false
	}
	if len(parts) < 4 || !validSegment(parts[3]) {
		return nil, nil, true
	}
	// The outer project and the native source URL are the only project
	// evidence available for several volume events on Incus 7.7.
	if event.Project == "" && sourceProject == "" && c.project != api.ProjectDefaultName {
		return nil, nil, true
	}
	key := Key{scope, parts[3]}
	if len(parts) == 4 && !knownObjectAction(lifecycle.Action) {
		return nil, nil, true
	}
	if !strings.HasSuffix(lifecycle.Action, "-renamed") {
		return []Key{key}, nil, false
	}
	if len(parts) > 4 {
		// A snapshot or backup rename does not rename its parent.
		return []Key{key}, nil, false
	}
	old, ok := lifecycle.Context["old_name"].(string)
	if !ok || !validSegment(old) || old == key.Name {
		return nil, nil, true
	}
	return []Key{key, {scope, old}}, nil, false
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
