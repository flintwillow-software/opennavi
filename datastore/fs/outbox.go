package fs

import (
	"encoding/base64"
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

// The peer outbox on disk, under the per-navi root:
//
//	peer-outbox/<naviID>/<id>.md      frontmatter = to/seq/times, body = base64 sealed envelope
//	peer-outbox/<naviID>/seq/<peer>.json   {"peer":"navi:x","seq":N}
//
// One file per message is the layout's answer to ADR 0046 decision 7: the
// ordered writer coalesces by key and replaces, so a single file for a whole
// mailbox would collapse distinct messages. Per-message files cannot.
//
// The sealed envelope is written base64 in the body so the file stays a text
// record a person can read and diff, the same choice the thought checkpoint
// makes. The bytes are already ciphertext sealed to the recipient, so they are
// stored as they will go on the wire.

// outboxDoc is the frontmatter of one peer-outbox message file; the body is
// the base64 sealed envelope.
type outboxDoc struct {
	ID        string `yaml:"id"`
	To        string `yaml:"to,omitempty"`
	Seq       uint64 `yaml:"seq"`
	SentAt    string `yaml:"sent_at,omitempty"`
	ExpiresAt string `yaml:"expires_at,omitempty"`
}

// outboxSeqDoc is the per-peer sequence high-water mark. The peer reference is
// stored inside the file as well as naming it, because the filename goes
// through safeName (which maps "navi:x" to "navi_x") and could not be reversed.
type outboxSeqDoc struct {
	Peer string `json:"peer"`
	Seq  uint64 `json:"seq"`
}

type outbox struct{ b *Backend }

func (o outbox) dir(from principal.Ref) string {
	return filepath.Join(o.b.root, dirPeerOutbox, safeName(from.String()))
}

func (o outbox) seqDir(from principal.Ref) string {
	return filepath.Join(o.dir(from), dirOutboxSeq)
}

func (o outbox) msgPath(from principal.Ref, id string) string {
	return filepath.Join(o.dir(from), safeName(id)+".md")
}

func (o outbox) seqPath(from, peer principal.Ref) string {
	return filepath.Join(o.seqDir(from), safeName(peer.String())+".json")
}

// SavePending writes one message file, replacing any file with the same id.
func (o outbox) SavePending(from principal.Ref, rec datastore.PeerOutboxRecord) error {
	o.b.writeMu.Lock()
	defer o.b.writeMu.Unlock()

	doc := outboxDoc{
		ID:        rec.ID,
		To:        rec.To.String(),
		Seq:       rec.Seq,
		SentAt:    formatTime(rec.SentAt),
		ExpiresAt: formatTime(rec.ExpiresAt),
	}
	body := []byte(base64.StdEncoding.EncodeToString(rec.Sealed))
	data, err := renderFrontmatter(doc, body)
	if err != nil {
		return err
	}
	return writeFile(o.msgPath(from, rec.ID), data)
}

// RemovePending deletes one message file; an unknown id is ErrOutboxNotFound
// rather than a silent success.
func (o outbox) RemovePending(from principal.Ref, id string) error {
	o.b.writeMu.Lock()
	defer o.b.writeMu.Unlock()

	path := o.msgPath(from, id)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return notFoundOutbox(from, id)
		}
		return fmt.Errorf("fs: peer outbox %s: remove %s: %w", from, path, err)
	}
	return nil
}

// LoadPending reads every message file for the sender, oldest SentAt first.
func (o outbox) LoadPending(from principal.Ref) ([]datastore.PeerOutboxRecord, error) {
	entries, err := os.ReadDir(o.dir(from))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []datastore.PeerOutboxRecord{}, nil
		}
		return nil, fmt.Errorf("fs: peer outbox %s: read %s: %w", from, o.dir(from), err)
	}
	out := []datastore.PeerOutboxRecord{}
	for _, e := range entries {
		if e.IsDir() || !isMessageFile(e.Name()) {
			continue
		}
		rec, ok, err := o.readMessage(from, filepath.Join(o.dir(from), e.Name()))
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].SentAt.Equal(out[j].SentAt) {
			return out[i].SentAt.Before(out[j].SentAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o outbox) readMessage(from principal.Ref, path string) (datastore.PeerOutboxRecord, bool, error) {
	data, exists, err := readFileSafe(path)
	if err != nil {
		return datastore.PeerOutboxRecord{}, false, err
	}
	if !exists {
		return datastore.PeerOutboxRecord{}, false, nil
	}
	meta, body, ok := splitFrontmatter(data)
	if !ok {
		return datastore.PeerOutboxRecord{}, false, nil
	}
	var doc outboxDoc
	if err := decodeFrontmatter(path, meta, &doc); err != nil {
		return datastore.PeerOutboxRecord{}, false, err
	}
	sent, err := parseTime(doc.SentAt)
	if err != nil {
		return datastore.PeerOutboxRecord{}, false, err
	}
	expires, err := parseTime(doc.ExpiresAt)
	if err != nil {
		return datastore.PeerOutboxRecord{}, false, err
	}
	sealed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(body)))
	if err != nil {
		return datastore.PeerOutboxRecord{}, false, fmt.Errorf("fs: %s: decode sealed envelope: %w", path, err)
	}
	to, err := principal.ParseLegacy(doc.To)
	if err != nil {
		return datastore.PeerOutboxRecord{}, false, fmt.Errorf("fs: %s: recipient: %w", path, err)
	}
	return datastore.PeerOutboxRecord{
		ID:        doc.ID,
		To:        to,
		Sealed:    sealed,
		Seq:       doc.Seq,
		SentAt:    sent,
		ExpiresAt: expires,
	}, true, nil
}

// SaveSeqHighWater writes one per-peer mark file; replace semantics is correct
// for a high-water mark.
func (o outbox) SaveSeqHighWater(from, peer principal.Ref, seq uint64) error {
	o.b.writeMu.Lock()
	defer o.b.writeMu.Unlock()

	data, err := json.Marshal(outboxSeqDoc{Peer: peer.String(), Seq: seq})
	if err != nil {
		return fmt.Errorf("fs: peer outbox %s: encode seq for %s: %w", from, peer, err)
	}
	return writeFile(o.seqPath(from, peer), append(data, '\n'))
}

// LoadSeqHighWater reads every mark file for the sender, keyed by peer
// reference string.
func (o outbox) LoadSeqHighWater(from principal.Ref) (map[string]uint64, error) {
	entries, err := os.ReadDir(o.seqDir(from))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]uint64{}, nil
		}
		return nil, fmt.Errorf("fs: peer outbox %s: read %s: %w", from, o.seqDir(from), err)
	}
	out := map[string]uint64{}
	for _, e := range entries {
		// Only the mark files: writeFile stages through a `.tmp-*` file in the
		// same directory, and a concurrent reader must not try to parse one.
		if e.IsDir() || !isSeqFile(e.Name()) {
			continue
		}
		path := filepath.Join(o.seqDir(from), e.Name())
		data, exists, err := readFileSafe(path)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		var doc outboxSeqDoc
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("fs: %s: parse seq mark: %w", path, err)
		}
		if doc.Peer == "" {
			continue
		}
		out[doc.Peer] = doc.Seq
	}
	return out, nil
}

// isMessageFile reports whether a directory entry is a message record: the
// seq/ subdirectory and anything without the .md suffix are not. The suffix
// test also skips writeFile's in-flight `.tmp-*` files, which carry no
// extension while they are being written.
func isMessageFile(name string) bool {
	return strings.HasSuffix(name, ".md")
}

// isSeqFile reports whether a directory entry is a sequence mark file,
// skipping the seq/ subdirectory and writeFile's in-flight `.tmp-*` files.
func isSeqFile(name string) bool {
	return strings.HasSuffix(name, ".json")
}

func notFoundOutbox(from principal.Ref, id string) error {
	return fmt.Errorf("fs: peer outbox %s: %w (id %s)", from, datastore.ErrOutboxNotFound, id)
}
