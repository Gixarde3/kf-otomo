package modmanifest

import (
	"bufio"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// CompatHeader is the first line every module migration carries. A core service's
// migration may say "-- otomo:compat breaking" with a note (docs/reference/compatibility.md);
// a module's may not, because a module is removed or rolled back without the core's
// release and its pre-release backup.
const CompatHeader = "-- otomo:compat backward"

// CheckMigrations applies the expand-only rule to the module's migration files: fsys is the
// module's folder (the one holding module.json). It returns nil when the manifest declares
// no migrations.
func (m *Manifest) CheckMigrations(fsys fs.FS) error {
	if m.Migrations == nil {
		return nil
	}
	files, err := fs.Glob(fsys, path.Join(m.Migrations.Dir, "*.sql"))
	if err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("migrations: %s holds no .sql file", m.Migrations.Dir)
	}
	sort.Strings(files)
	var errs Errors
	for _, f := range files {
		first, err := firstLine(fsys, f)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", f, err))
			continue
		}
		if first != CompatHeader {
			errs = append(errs, fmt.Sprintf("%s: the first line must be %q (found %q); a module's migrations are expand-only", f, CompatHeader, first))
		}
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

func firstLine(fsys fs.FS, name string) (string, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if sc.Scan() {
		return strings.TrimRight(sc.Text(), "\r"), nil
	}
	return "", sc.Err()
}
