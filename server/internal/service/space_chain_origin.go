package service

import "encoding/json"

const spaceChainOriginMetadataKey = "routed_from_space_chain"

// SpaceChainOrigin says which Space Chain routed a fact into this Space, and
// from which Space. It is a hint for finding routed memories: a metadata edit
// can change it, so nothing may use it to make a decision. It holds IDs only,
// because readers of this Space may have no access to the source Space.
type SpaceChainOrigin struct {
	ChainID               string `json:"chain_id"`
	SourceExternalSpaceID string `json:"source_external_space_id,omitempty"`
}

// factProvenance is where the facts of one reconcile run came from.
type factProvenance struct {
	external   *ExternalProvenance
	spaceChain *SpaceChainOrigin
}

// apply records the provenance on the metadata of a new memory revision and
// drops what an earlier revision recorded, so a direct write that updates a
// routed memory is not taken for a routed one.
func (p factProvenance) apply(metadata json.RawMessage) json.RawMessage {
	return setSpaceChainOriginMetadata(SetExternalProvenanceMetadata(metadata, p.external), p.spaceChain)
}

func setSpaceChainOriginMetadata(existing json.RawMessage, origin *SpaceChainOrigin) json.RawMessage {
	var payload map[string]json.RawMessage
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &payload); err != nil {
			payload = nil
		}
	}
	if origin == nil {
		if _, ok := payload[spaceChainOriginMetadataKey]; !ok {
			return existing
		}
		delete(payload, spaceChainOriginMetadataKey)
		if len(payload) == 0 {
			return nil
		}
	} else {
		raw, err := json.Marshal(origin)
		if err != nil {
			return existing
		}
		if payload == nil {
			payload = map[string]json.RawMessage{}
		}
		payload[spaceChainOriginMetadataKey] = raw
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return existing
	}
	return raw
}
