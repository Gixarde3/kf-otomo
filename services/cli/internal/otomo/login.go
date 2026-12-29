package otomo

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

// runLogin is the human sign-in: email, hidden password and, when the account has a
// second factor, a hidden code. It refuses to run without a terminal, so it cannot be
// driven by an agent piping secrets in; agents use a token minted in the admin UI.
func runLogin(stdio IO, out *printer, g Globals) int {
	if !stdio.TTY {
		return out.fail("login", nil, Fail("refused_by_policy", "otomo login is for a person at a terminal and reads a password").
			WithHint("Agents never log in: a person mints an agent token in the admin UI (account menu, Connect an agent) and sets OTOMO_TOKEN."))
	}
	env, e := ResolveEnv(g.Env)
	if e != nil {
		return out.fail("login", nil, e)
	}
	r := bufio.NewReader(stdio.In)
	fmt.Fprintf(stdio.Err, "Signing in to %s\nEmail: ", env.Describe())
	email, _ := r.ReadString('\n')
	email = strings.TrimSpace(email)
	if email == "" {
		return out.fail("login", &env, Fail("usage", "an email is required"))
	}
	password, err := readHidden(stdio, r, "Password: ")
	if err != nil {
		return out.fail("login", &env, Fail("usage", "%v", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cred, le := Login(ctx, env, email, password, func() (string, error) {
		return readHidden(stdio, r, "Code from your authenticator app (or a recovery code): ")
	})
	password = ""
	if le != nil {
		if le.Upstream != nil && le.Upstream.Status == 401 {
			le = Fail("auth_failed", "the email, password or code was not accepted").WithHint("Check them and try again; repeated failures lock the account for a while.")
		}
		return out.fail("login", &env, le)
	}
	f, ferr := LoadCreds()
	if ferr != nil {
		return out.fail("login", &env, Fail("internal", "%v", ferr))
	}
	f.Environments[env.Name] = cred
	if err := SaveCreds(f); err != nil {
		return out.fail("login", &env, Fail("internal", "signed in, but could not save credentials: %v", err))
	}
	path, _ := credPath()
	out.result("login", &env, map[string]any{
		"user": cred.UserName, "roles": cred.Roles, "role": HighestRole(cred.Roles),
		"access_expires_at": cred.ExpiresAt.UTC().Format(time.RFC3339), "refreshable": cred.RefreshCookie != "",
		"saved_to": path,
		"note":     "Stored for this computer user only. To give an agent access, mint an agent token in the admin UI instead of sharing this login.",
	}, false)
	return ExitOK
}

// readHidden prompts on stderr and reads a line with echo off.
func readHidden(stdio IO, r *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(stdio.Err, prompt)
	f, ok := stdio.In.(*os.File)
	if !ok {
		return "", fmt.Errorf("hidden input needs a terminal")
	}
	var line string
	err := withEchoOff(f, func() error {
		var rerr error
		line, rerr = r.ReadString('\n')
		if rerr != nil && line == "" {
			return rerr
		}
		return nil
	})
	fmt.Fprintln(stdio.Err)
	if err != nil {
		return "", fmt.Errorf("cannot read hidden input: %v", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// IsTerminal reports whether f is an interactive terminal.
func IsTerminal(f *os.File) bool { return isTerminal(f) }
