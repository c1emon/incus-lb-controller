// Package claims exposes the installed Service policy for live preflight comparison.
package claims

import _ "embed"

//go:embed services.yaml
var ServicePolicy string
