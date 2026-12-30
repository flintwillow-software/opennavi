package fs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/principal"
)

// The peer inbox on disk, under the per-navi root:
//
//	peer-inbox/<naviID>/seen/<id>.json      {"id":"…","from":"navi:x","seq":N}
//	peer-inbox/<naviID>/order/<peer>.json   {"peer":"navi:x","seq":N}
//
// One file per seen id is the layout's answer to ADR 0071 decision 2: the
// ordered writer coalesces by key and replaces, so a single file for the whole
// seen set would keep one id. Per-id files cannot. The order mark is one file
// per peer, where replace semantics is correct.
//
// Both files are small JSON documents — the state is ids and marks, not
// payload — so the layout stays a text record a person can read and diff, the
// same choice the outbox makes.

// inboxSeenDoc is one seen-id record. The id and sender are stored inside the
// file as well as naming it, because the filename goes through safeName (which
// maps "navi:x" to "navi_x" and could not be reversed).
type inboxSeenDoc struct {
	ID   string `json:"id"`
	From string `json:"from,omitempty"`
	Seq  uint64 `json:"seq"`
}

// inboxOrderDoc is the per-sender ordering high-water mark. As with the seen
// doc, the peer reference is stored inside the file as well as naming it.
type inboxOrderDoc struct {
	Peer string `json:"peer"`
	Seq  uint64 `json:"seq"`
}

type inbox struct{ b *Backend }

func (i inbox) dir(owner principal.Ref) string {
	return filepath.Join(i.b.root, dirPeerInbox, safeName(owner.String()))
}

func (i inbox) seenDir(owner principal.Ref) string {
	return filepath.Join(i.dir(owner), dirInboxSeen)
}

func (i inbox) orderDir(owner principal.Ref) string {
	return filepath.Join(i.dir(owner), dirInboxOrder)
}

func (i inbox) seenPath(owner principal.Ref, id string) string {
	return filepath.Join(i.seenDir(owner), safeName(id)+".json")
}

func (i inbox) orderPath(owner, peer principal.Ref) string {
	return filepath.Join(i.orderDir(owner), safeName(peer.String())+".json")
}

// SaveSeen writes one seen-id file, replacing any file with the same id.
func (i inbox) SaveSeen(owner principal.Ref, rec datastore.SeenID) error {
	i.b.writeMu.Lock()
	defer i.b.writeMu.Unlock()

	data, err := json.Marshal(inboxSeenDoc{ID: rec.ID, From: rec.From.String(), Seq: rec.Seq})
	if err != nil {
		return fmt.Errorf("fs: peer inbox %s: encode seen %s: %w", owner, rec.ID, err)
	}
	return writeFile(i.seenPath(owner, rec.ID), append(data, '\n'))
}

// RemoveSeen deletes one seen-id file; an unknown id is ErrInboxNotFound
// rather than a silent success.
func (i inbox) RemoveSeen(owner principal.Ref, id string) error {
	i.b.writeMu.Lock()
	defer i.b.writeMu.Unlock()

	path := i.seenPath(owner, id)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return notFoundInbox(owner, id)
		}
		return fmt.Errorf("fs: peer inbox %s: remove %s: %w", owner, path, err)
	}
	return nil
}

// LoadSeen reads every seen-id file for the receiver, ordered by id.
func (i inbox) LoadSeen(owner principal.Ref) ([]datastore.SeenID, error) {
	entries, err := os.ReadDir(i.seenDir(owner))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []datastore.SeenID{}, nil
		}
		return nil, fmt.Errorf("fs: peer inbox %s: read %s: %w", owner, i.seenDir(owner), err)
	}
	out := []datastore.SeenID{}
	for _, e := range entries {
		// Only the seen files: writeFile stages through a `.tmp-*` file in the
		// same directory, and a concurrent reader must not try to parse one.
		if e.IsDir() || !isSeenFile(e.Name()) {
			continue
		}
		path := filepath.Join(i.seenDir(owner), e.Name())
		data, exists, err := readFileSafe(path)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		var doc inboxSeenDoc
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("fs: %s: parse seen id: %w", path, err)
		}
		if doc.ID == "" {
			continue
		}
		rec := datastore.SeenID{ID: doc.ID, Seq: doc.Seq}
		if strings.TrimSpace(doc.From) != "" {
			from, err := principal.ParseLegacy(doc.From)
			if err != nil {
				return nil, fmt.Errorf("fs: %s: sender: %w", path, err)
			}
			rec.From = from
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// SaveOrderHighWater writes one per-peer mark file; replace semantics is
// correct for a high-water mark.
func (i inbox) SaveOrderHighWater(owner, peer principal.Ref, seq uint64) error {
	i.b.writeMu.Lock()
	defer i.b.writeMu.Unlock()

	data, err := json.Marshal(inboxOrderDoc{Peer: peer.String(), Seq: seq})
	if err != nil {
		return fmt.Errorf("fs: peer inbox %s: encode order for %s: %w", owner, peer, err)
	}
	return writeFile(i.orderPath(owner, peer), append(data, '\n'))
}

// LoadOrderHighWater reads every mark file for the receiver, keyed by peer
// reference string.
func (i inbox) LoadOrderHighWater(owner principal.Ref) (map[string]uint64, error) {
	entries, err := os.ReadDir(i.orderDir(owner))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]uint64{}, nil
		}
		return nil, fmt.Errorf("fs: peer inbox %s: read %s: %w", owner, i.orderDir(owner), err)
	}
	out := map[string]uint64{}
	for _, e := range entries {
		if e.IsDir() || !isSeenFile(e.Name()) {
			continue
		}
		path := filepath.Join(i.orderDir(owner), e.Name())
		data, exists, err := readFileSafe(path)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		var doc inboxOrderDoc
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("fs: %s: parse order mark: %w", path, err)
		}
		if doc.Peer == "" {
			continue
		}
		out[doc.Peer] = doc.Seq
	}
	return out, nil
}

// isSeenFile reports whether a directory entry is an inbox state file,
// skipping the subdirectories and writeFile's in-flight `.tmp-*` files.
func isSeenFile(name string) bool {
	return strings.HasSuffix(name, ".json")
}

func notFoundInbox(owner principal.Ref, id string) error {
	return fmt.Errorf("fs: peer inbox %s: %w (id %s)", owner, datastore.ErrInboxNotFound, id)
}
