// Command conformance is the SDK conformance suite for otomo's player protocol
// (docs/reference/protocol/conformance.md).
//
// The SDK under test runs as a separate process, an adapter, that reads one JSON command per
// line on stdin and writes one JSON answer per line on stdout. The runner starts adapters,
// prepares each scenario on a running stack through operator and internal APIs, drives the SDK
// through its adapter, and checks both the answers and what the server recorded.
//
//	conformance run -stack <file> [-scenarios a,b] [-log f] [-report f] -- <adapter command...>
//	conformance list
//	conformance prepare -stack <file>      publish the suite's release (a stack's first content)
//	conformance keys <dir> <name>...      service keys, as generate-secrets.sh writes them
//	conformance staff-key <pem> <jwks>    the staff identity stand-in's key pair
//	conformance fixtures [flags]          staff JWKS and the fake game-server fleet
//
// It has no dependencies beyond the standard library.
package main

import (
	"errors"
	"fmt"
	"os"
)

const usage = `usage:
  conformance run -stack <file> [-scenarios a,b] [-log f] [-report f] -- <adapter command...>
  conformance list
  conformance prepare -stack <file>
  conformance keys <dir> <name>...
  conformance staff-key <pem> <jwks>
  conformance fixtures -staff-jwks f -allocator url -gameserver-key f [-listen addr] [-servers n] [-udp-base port]`

func main() {
	if err := dispatch(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "conformance:", err)
		os.Exit(1)
	}
}

func dispatch(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "run":
		return run(args[1:])
	case "list":
		return run([]string{"-list"})
	case "prepare":
		return prepareCmd(args[1:])
	case "keys":
		if len(args) < 3 {
			return errors.New("usage: conformance keys <dir> <name>...")
		}
		return writeServiceKeys(args[1], args[2:])
	case "staff-key":
		if len(args) != 3 {
			return errors.New("usage: conformance staff-key <pem> <jwks>")
		}
		return writeStaffKey(args[1], args[2])
	case "fixtures":
		return fixtures(args[1:])
	default:
		return errors.New(usage)
	}
}
