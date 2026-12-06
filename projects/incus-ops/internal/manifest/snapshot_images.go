package manifest

import "encoding/json"

// translateSnapshotImages keeps journals written before inline sources readable.
func translateSnapshotImages(resources []json.RawMessage) ([]json.RawMessage, error) {
	images := make(map[MetadataKey]ImageSpec)
	for _, resource := range resources {
		var env envelope
		if decodeStrict(resource, &env) != nil {
			return nil, errInvalidSnapshot
		}
		if env.Kind != "Image" {
			continue
		}
		var spec ImageSpec
		key := MetadataKey{env.Metadata.Project, env.Metadata.Name}
		if env.APIVersion != Version || !validName(key.Project) || !validName(key.Name) ||
			ManagementName(key.Name) || images[key].Architecture != "" ||
			len(env.Spec) == 0 || decodeStrict(env.Spec, &spec) != nil || spec.normalize() != nil {
			return nil, errInvalidSnapshot
		}
		images[key] = spec
	}

	if len(images) == 0 {
		return resources, nil
	}

	translated := make([]json.RawMessage, 0, len(resources))
	for _, resource := range resources {
		var env envelope
		if err := decodeStrict(resource, &env); err != nil {
			return nil, errInvalidSnapshot
		}
		switch env.Kind {
		case "Image":
			continue
		case InstanceKind:
			var legacy struct {
				InstanceSpec
				ImageRef *NamedReference `json:"imageRef,omitempty"`
			}
			if len(env.Spec) == 0 || decodeStrict(env.Spec, &legacy) != nil {
				return nil, errInvalidSnapshot
			}
			if legacy.ImageRef != nil {
				image, ok := images[MetadataKey{env.Metadata.Project, legacy.ImageRef.Name}]
				if !ok || !resolveImageSource(&legacy.InstanceSpec, image) {
					return nil, errInvalidSnapshot
				}
				var err error
				if env.Spec, err = json.Marshal(legacy.InstanceSpec); err != nil {
					return nil, errInvalidSnapshot
				}
				if resource, err = json.Marshal(env); err != nil {
					return nil, errInvalidSnapshot
				}
			}
		}
		translated = append(translated, resource)
	}
	return translated, nil
}

// resolveImageSource converts an Image reference to the inline representation
// before validating type, credentials and lifecycle.
func resolveImageSource(instance *InstanceSpec, image ImageSpec) bool {
	architecture := instance.Incus.Architecture
	if instance.Source != nil || (architecture != nil && *architecture != image.Architecture) {
		return false
	}
	instance.Source = &image.Source
	instance.Incus.Architecture = &image.Architecture
	return true
}
