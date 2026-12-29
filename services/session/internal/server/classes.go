package server

import (
	"fmt"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/session/internal/api"
)

// CheckClasses is R26 for this service (design/25-ops-gates.md): every route on
// the public and the internal listener names a class in the registry, and every internal
// route is class internal. session.go runs it before it opens anything, so a route nobody
// classified is a failed start rather than a route every window leaves open.
func CheckClasses() error { return checkClasses(api.Routes(), internalRoutes()) }

func checkClasses(public []api.Route, internal []internalRoute) error {
	for _, rt := range public {
		if err := gatepolicy.CheckRoute(rt.Pattern(), rt.Class); err != nil {
			return err
		}
	}
	for _, rt := range internal {
		if err := gatepolicy.CheckRoute(rt.Pattern, rt.Class); err != nil {
			return err
		}
		if rt.Class != gatepolicy.ClassInternal {
			return fmt.Errorf("route %s on the internal listener has class %q, not internal", rt.Pattern, rt.Class)
		}
	}
	return nil
}
