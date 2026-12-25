package hub

import (
	"fmt"
	"os"

	"github.com/flintwillow-software/opennavi/navi"
)

// LoadTrustSource reads the hub's optional trust store (trust.yaml in the
// config dir) and returns it as a navi.TrustSource — the same
// principals-and-keys document format a navi's NewFileTrustStore reads
// (ADR 0021 decision 6), holding the public keys the hub accepts a relay
// presence assertion's signature against.
//
// A missing file is not an error: the hub trusts no discovery assertion and
// lists no relay navis — a hand-listed peer still works, because a direct
// `peers:` entry does not need an assertion. Present but malformed is a clear
// error.
func LoadTrustSource(path string) (navi.TrustSource, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("hub: trust %s: %w", path, err)
	}
	src, err := navi.NewFileTrustStore(navi.FileTrustStoreConfig{Path: path})
	if err != nil {
		return nil, fmt.Errorf("hub: trust %s: %w", path, err)
	}
	return src, nil
}
