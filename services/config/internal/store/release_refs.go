package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/config/internal/tables"
)

// ErrDanglingRefs is returned by Publish (and so by an approved proposal) when a version
// in the release references a row that no version in the same release has (design/17
// CFG-F3, D3). A release is what the game receives, so it is the one place a dangling
// reference must be impossible.
var ErrDanglingRefs = errors.New("release has dangling references")

// RefIssue is one reference a release cannot satisfy: the namespace holding it, where in
// that namespace's document, and why.
type RefIssue struct {
	Namespace string `json:"namespace"`
	Pointer   string `json:"pointer"`
	Message   string `json:"message"`
}

// DanglingRefsError is the concrete form of ErrDanglingRefs.
type DanglingRefsError struct {
	Issues []RefIssue
}

func (e *DanglingRefsError) Error() string {
	first := e.Issues[0]
	return fmt.Sprintf("release has %d dangling reference(s), first %s %s: %s",
		len(e.Issues), first.Namespace, first.Pointer, first.Message)
}

func (e *DanglingRefsError) Unwrap() error { return ErrDanglingRefs }

// maxRefIssues bounds the issues one refusal carries.
const maxRefIssues = 100

// checkReleaseRefs resolves every x-otomo-ref of every version in the release against
// the versions in the same release, each read under the schema it was cut with. A
// reference into a namespace the release leaves out is dangling too: the game would get
// the key and no row.
//
// Bodies are read only for namespaces whose schema declares a reference, and for the
// namespaces those references name, so a release without references reads no documents.
func checkReleaseRefs(ctx context.Context, tx pgx.Tx, versions []PublishVersion) error {
	env := &SchemaEnv{ctx: ctx, q: tx}

	type member struct {
		version int
		model   tables.Model
		doc     any
		loaded  bool
	}
	members := make(map[string]*member, len(versions))
	for _, pv := range versions {
		var schemaBody []byte
		err := tx.QueryRow(ctx, `
SELECT s.body FROM config_version v
  JOIN config_schema s ON s.namespace = v.namespace AND s.schema_version = v.schema_version
 WHERE v.namespace = $1 AND v.version = $2`, pv.Namespace, pv.Version).Scan(&schemaBody)
		if err != nil {
			return fmt.Errorf("store: release schema %s v%d: %w", pv.Namespace, pv.Version, err)
		}
		m, _ := tables.Read(schemaBody)
		members[pv.Namespace] = &member{version: pv.Version, model: m}
	}

	load := func(ns string, m *member) (any, error) {
		if !m.loaded {
			v, ok, err := env.VersionOf(ns, m.version)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("store: release version %s v%d vanished", ns, m.version)
			}
			doc, err := tables.Decode(v.Body)
			if err != nil {
				return nil, fmt.Errorf("store: release version %s v%d: %w", ns, m.version, err)
			}
			m.doc, m.loaded = doc, true
		}
		return m.doc, nil
	}

	var issues []RefIssue
	var failed error
	for _, pv := range versions {
		src := members[pv.Namespace]
		if len(src.model.Refs) == 0 {
			continue
		}
		doc, err := load(pv.Namespace, src)
		if err != nil {
			return err
		}
		cache := map[[2]string]tables.Target{}
		resolve := func(ref tables.Ref) tables.Target {
			key := [2]string{ref.Namespace, ref.Table}
			if t, ok := cache[key]; ok {
				return t
			}
			t := func() tables.Target {
				target, ok := members[ref.Namespace]
				if !ok {
					return tables.Target{Problem: fmt.Sprintf("%s is not in this release, so nothing it references can be found", ref.Namespace)}
				}
				if problem := tables.TargetProblem(ref, target.model); problem != "" {
					return tables.Target{Problem: fmt.Sprintf("%s version %d: %s", ref.Namespace, target.version, problem)}
				}
				table, _ := target.model.TableAt(ref.Table)
				targetDoc, err := load(ref.Namespace, target)
				if err != nil {
					failed = err
					return tables.Target{Keys: map[string]bool{}}
				}
				return tables.Target{Keys: tables.Keys(table, targetDoc)}
			}()
			cache[key] = t
			return t
		}
		for _, is := range tables.RefIssues(src.model, doc, resolve) {
			issues = append(issues, RefIssue{
				Namespace: pv.Namespace,
				Pointer:   is.Pointer,
				Message:   fmt.Sprintf("version %d: %s", pv.Version, is.Message),
			})
		}
		if failed != nil {
			return failed
		}
		if len(issues) >= maxRefIssues {
			issues = issues[:maxRefIssues]
			break
		}
	}
	if len(issues) > 0 {
		return &DanglingRefsError{Issues: issues}
	}
	return nil
}
