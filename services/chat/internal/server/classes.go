package server

import (
	"fmt"

	"github.com/otomo-live/otomo/services/gatepolicy"
)

// CheckClasses is R26 for this service (design/25-ops-gates.md): every route chat
// serves names a class in the registry, and every one of them is class internal. chat.go runs it
// before it opens anything, so a route nobody classified is a failed start rather than a route
// every maintenance window leaves open.
//
// The player listener's routes are checked against the registry as well, but are not internal:
// they are what the gateway routes players to. Every route on the service-key listener must be
// internal.
func CheckClasses() error {
	if err := checkClasses(specs()); err != nil {
		return err
	}
	for _, rt := range playerSpecs() {
		if err := gatepolicy.CheckRoute(rt.Pattern, rt.Class); err != nil {
			return err
		}
	}
	return nil
}

// checkClasses takes the table so a test can hand it one that is wrong on purpose.
func checkClasses(routes []internalRoute) error {
	if len(routes) == 0 {
		return fmt.Errorf("chat serves no routes: CheckClasses has nothing to check")
	}
	for _, rt := range routes {
		if err := gatepolicy.CheckRoute(rt.Pattern, rt.Class); err != nil {
			return err
		}
		if rt.Class != gatepolicy.ClassInternal {
			return fmt.Errorf("route %s is on the service-key listener with class %q, not internal", rt.Pattern, rt.Class)
		}
	}
	return nil
}
