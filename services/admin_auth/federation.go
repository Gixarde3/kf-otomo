package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
)

// federationMintKey reads ADMIN_AUTH_FEDERATION_MINT_KEY_FILE (design/48 §6): the shared key this
// stack's gateway_dev presents to mint a federated request's token. Unset: no mint route. The file
// must not be readable by group or other, as for every key file here, and holds at least 32 bytes.
func federationMintKey(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	if os.PathSeparator != '\\' {
		st, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if st.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%s is readable by group or other (mode %o); chmod 600 it", path, st.Mode().Perm())
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key := bytes.TrimSpace(raw)
	if len(key) < 32 {
		return nil, errors.New("the key is shorter than 32 bytes; generate-secrets.sh writes one")
	}
	return key, nil
}
