package installer

import _ "embed"

//go:embed install-node.sh
var NodeInstallScript []byte
