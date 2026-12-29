// Package modules holds the module manifests this gateway ships with
// (services/gatepolicy/modmanifest), one folder per module with its module.json. They are
// embedded, so the image is built from this folder alone, as every service image is.
//
// The gateway reads them only when GATEWAY_MODULE_ROUTES is on; otherwise the compiled
// table in internal/router is served. router.TestModuleRoutesMatchCompiled keeps the two
// identical for every group a manifest here declares.
package modules

import "embed"

// FS is this folder: <name>/module.json for each module.
//
//go:embed */module.json
var FS embed.FS
