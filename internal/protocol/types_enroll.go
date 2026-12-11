package protocol

// NodeSelfUpdateParams asks a connected litchi-node daemon to download, verify,
// atomically replace its own binary, and exit for systemd restart.
type NodeSelfUpdateParams struct {
	Version string `json:"version,omitempty"`
}

// NodeUpdateBaseImageParams asks a connected litchi-node daemon to import a
// prebuilt base VM image (or rebuild locally via build-base.sh) in the background.
type NodeUpdateBaseImageParams struct {
	RebuildLocally bool   `json:"rebuild_locally,omitempty"`
	Version        string `json:"version,omitempty"`
}

// NodeActionResponse is returned by node management RPCs (self-update, base image update).
type NodeActionResponse struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}
