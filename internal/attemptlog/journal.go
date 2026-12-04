// Package attemptlog records dispatch intent before an inference transport is
// called. It is a bounded, single-node M1 primitive, not a retry queue. A
// recovered intent is ambiguous: it proves neither transmission nor execution.
// Sealed segments are retained; there is no automatic replay or pruning.
package attemptlog

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	filename    = "dispatch-intents.v1"
	header      = "go-router/dispatch-intents/v1\n"
	maxLine     = 4096
	maxBytes    = 32 << 20 // Refuse new dispatch, never evict old receipts.
	segmentSeal = "go-router/dispatch-intents/next-segment/v1\n"
)

// Options bounds disk use and commit batching without deleting receipts.
// Zero values select 128 x 32 MiB segments and batches of 64 with a 1 ms window.
type Options struct {
	SegmentBytes int64
	MaxSegments  int
	BatchSize    int
	BatchWindow  time.Duration
	// Observer, when set, receives durable records for metrics and logs. It
	// never influences dispatch; see Observer.
	Observer Observer
}

func (o Options) limits() (Options, error) {
	if o.SegmentBytes == 0 {
		o.SegmentBytes = maxBytes
	}
	if o.MaxSegments == 0 {
		o.MaxSegments = 128
	}
	if o.BatchSize == 0 {
		o.BatchSize = 64
	}
	if o.BatchWindow == 0 {
		o.BatchWindow = time.Millisecond
	}
	if o.SegmentBytes < maxLine+int64(len(header)+len(segmentSeal)) || o.SegmentBytes > maxBytes || o.MaxSegments < 1 || o.MaxSegments > 128 {
		return Options{}, ErrInvalid
	}
	if o.BatchSize < 1 || o.BatchSize > 256 || o.BatchWindow < 0 || o.BatchWindow > 10*time.Millisecond {
		return Options{}, ErrInvalid
	}
	return o, nil
}

var (
	ErrUnavailable = errors.New("dispatch intent journal unavailable")
	ErrInvalid     = errors.New("invalid dispatch intent metadata")
	ErrDuplicate   = errors.New("dispatch attempt already recorded")
	ErrCorrupt     = errors.New("invalid dispatch intent journal; refusing to recover")
	ErrFull        = errors.New("dispatch intent journal capacity reached")
)

// Intent accepts only locally assigned IDs and registered catalog references.
// Never pass credentials, prompts, URLs, headers, or client-supplied free text
// as identifiers. BodyDigest is the SHA-256 digest, not the request body.
type Intent struct {
	RequestID    string            `json:"request_id"`
	AttemptID    string            `json:"attempt_id"`
	Provider     string            `json:"provider"`
	Model        string            `json:"model"`
	ConnectionID string            `json:"connection_id"`
	Operation    string            `json:"operation"`
	BodyDigest   [sha256.Size]byte `json:"body_digest"`
}

// Record is an intent or a final observation bound to that intent. Legacy intent
// bytes are unchanged; readers without outcome support reject new records.
type Record struct {
	Intent    Intent   `json:"intent"`
	UnixMilli int64    `json:"unix_milli"`
	Outcome   *Outcome `json:"outcome,omitempty"`
}

type syncWriter interface {
	io.Writer
	Sync() error
}

// Journal must not be copied after opening. A mutex serializes callers and a
// nonblocking advisory lock excludes other cooperating owners of the same file.
type Journal struct {
	mu         sync.Mutex
	file       *os.File
	anchor     *os.File
	dir        *os.File
	writer     syncWriter
	seen       map[string]recordLocation
	size       int64
	failed     bool
	segment    int
	options    Options
	queueMu    sync.Mutex
	queue      chan *pendingIntent
	workerDone chan struct{}
	closing    bool
}

type pendingIntent struct {
	intent  Intent
	outcome *Outcome
	done    chan error
	err     error
}

type recordLocation struct {
	offset  int64
	length  int
	segment int
	final   bool
}

// Create exclusively initializes the fixed journal filename in an existing
// owner-only directory. Ancestors and directory entries must remain under
// trusted operator control. Never call Create as a fallback for failed Open.
// Requires a local filesystem honoring advisory locks and file/directory sync.
func Create(dir string) (*Journal, error) { return CreateWithOptions(dir, Options{}) }

func CreateWithOptions(dir string, options Options) (*Journal, error) {
	return open(dir, true, options)
}

// Open recovers an existing journal, never creates or repairs one. Missing,
// corrupt, truncated and unrecognized records are not treated as empty. Like
// any standalone append log it cannot detect external rollback to a previous
// complete copy; backups and deliberate recovery require operator coordination.
func Open(dir string) (*Journal, error) { return OpenWithOptions(dir, Options{}) }

func OpenWithOptions(dir string, options Options) (*Journal, error) { return open(dir, false, options) }

func open(dir string, create bool, options Options) (*Journal, error) {
	options, err := options.limits()
	if err != nil {
		return nil, err
	}
	d, f, err := openOwnedFile(dir, create)
	if err != nil {
		return nil, err
	}
	ok := false
	j := &Journal{file: f, anchor: f, dir: d, writer: f, seen: make(map[string]recordLocation), options: options}
	defer func() {
		if !ok {
			_ = j.Close()
		}
	}()
	count, err := j.segmentCount()
	if err != nil {
		return nil, err
	}
	if create {
		if count != 1 {
			return nil, ErrCorrupt
		}
		if !writeSync(f, []byte(header)) {
			return nil, ErrUnavailable
		}
		j.size = int64(len(header))
	} else {
		for i := 0; i < count; i++ {
			if i > 0 {
				next, err := openSegmentFile(d, segmentName(i), false)
				if err != nil {
					return nil, err
				}
				if j.file != j.anchor {
					_ = j.file.Close()
				}
				j.file, j.writer, j.segment = next, next, i
			}
			sealed, err := j.recover()
			if err != nil {
				return nil, err
			}
			if sealed != (i < count-1) {
				return nil, ErrCorrupt
			}
			// A previous process may have died after writing but before syncing.
			if j.file.Sync() != nil {
				return nil, ErrUnavailable
			}
		}
	}
	// Also sync the directory on reopen after an interrupted initialization.
	if d.Sync() != nil {
		return nil, ErrUnavailable
	}
	j.queue = make(chan *pendingIntent, options.BatchSize)
	j.workerDone = make(chan struct{})
	go j.commitWorker()
	ok = true
	return j, nil
}

func segmentName(index int) string {
	if index == 0 {
		return filename
	}
	return fmt.Sprintf("%s.%06d", filename, index)
}

func (j *Journal) segmentCount() (int, error) {
	entries, err := j.dir.ReadDir(-1)
	if err != nil {
		return 0, ErrUnavailable
	}
	indices := map[int]bool{0: true}
	last := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, filename+".") {
			continue
		}
		index, err := strconv.Atoi(strings.TrimPrefix(name, filename+"."))
		if err != nil || index < 1 || segmentName(index) != name || index >= j.options.MaxSegments {
			return 0, ErrCorrupt
		}
		indices[index] = true
		if index > last {
			last = index
		}
	}
	if len(indices) != last+1 {
		return 0, ErrCorrupt
	}
	return last + 1, nil
}

func validID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') {
			continue
		}
		if i > 0 && (c == '-' || c == '_' || c == '.' || c == '/' || c == ':') {
			continue
		}
		return false
	}
	return !strings.Contains(s, "://")
}

// ValidRouteIDs reports whether routing metadata is representable in a dispatch
// intent. Callers can validate configured routes without writing a probe.
func ValidRouteIDs(provider, model, connection string) bool {
	return validID(provider) && validID(model) && validID(connection)
}

func (in Intent) valid() bool {
	return validID(in.RequestID) && validID(in.AttemptID) && ValidRouteIDs(in.Provider, in.Model, in.ConnectionID) && validID(in.Operation)
}

func lineFor(r Record) []byte {
	// This concrete struct has no unsupported JSON values.
	data, _ := json.Marshal(r)
	h := sha256.Sum256(data)
	line := make([]byte, hex.EncodedLen(len(h)), len(data)+66)
	hex.Encode(line, h[:])
	line = append(line, '\t')
	line = append(line, data...)
	return append(line, '\n')
}

func (j *Journal) recover() (bool, error) {
	st, err := j.file.Stat()
	if err != nil {
		return false, ErrUnavailable
	}
	if st.Size() > j.options.SegmentBytes {
		return false, ErrFull
	}
	br := bufio.NewReaderSize(j.file, maxLine)
	b, err := br.ReadSlice('\n')
	if err != nil || string(b) != header {
		return false, ErrCorrupt
	}
	j.size = int64(len(header))
	sealed := false
	for {
		line, err := br.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil || sealed {
			return false, ErrCorrupt
		}
		if string(line) == segmentSeal {
			sealed = true
			j.size += int64(len(line))
			continue
		}
		r, valid := decodeRecord(line)
		if !valid {
			return false, ErrCorrupt
		}
		previous, found := j.seen[r.Intent.AttemptID]
		if r.Outcome == nil && found || r.Outcome != nil && (!found || previous.final) {
			return false, ErrCorrupt
		}
		if r.Outcome != nil {
			original, err := j.readRecord(r.Intent.AttemptID, previous)
			if err != nil || original.Intent != r.Intent || r.UnixMilli < original.UnixMilli {
				return false, ErrCorrupt
			}
		}
		j.seen[r.Intent.AttemptID] = recordLocation{offset: j.size, length: len(line), segment: j.segment, final: r.Outcome != nil}
		j.size += int64(len(line))
	}
	return sealed, nil
}

func decodeRecord(line []byte) (Record, bool) {
	var r Record
	if len(line) < 66 || line[64] != '\t' || line[len(line)-1] != '\n' || json.Unmarshal(line[65:len(line)-1], &r) != nil || !r.Intent.valid() || r.UnixMilli <= 0 || r.Outcome != nil && !r.Outcome.valid() {
		return r, false
	}
	// Canonical bytes also reject unknown/duplicate fields and torn records.
	return r, bytes.Equal(lineFor(r), line)
}

func (j *Journal) rotate() error {
	if j.segment+1 >= j.options.MaxSegments {
		return ErrFull
	}
	next, err := openSegmentFile(j.dir, segmentName(j.segment+1), true)
	if err != nil {
		j.failed = true
		return ErrUnavailable
	}
	ok := false
	defer func() {
		if !ok {
			_ = next.Close()
		}
	}()
	// Persist the next empty file before sealing. A v1 reader must reject the
	// seal rather than ignore receipts in files it does not know about.
	if !writeSync(next, []byte(header)) || j.dir.Sync() != nil || !writeSync(j.writer, []byte(segmentSeal)) {
		j.failed = true
		return ErrUnavailable
	}
	if j.file != j.anchor && j.file.Close() != nil {
		j.failed = true
		return ErrUnavailable
	}
	j.file, j.writer = next, next
	j.segment++
	j.size = int64(len(header))
	ok = true
	return nil
}

func writeSync(w syncWriter, line []byte) bool {
	n, err := w.Write(line)
	return err == nil && n == len(line) && w.Sync() == nil
}

// RecordIntent is the dispatch barrier. Only a nil return permits the caller
// to proceed to transport once. After any ambiguous write or sync the handle
// fails closed; opening the file again recovers records without resending.
func (j *Journal) RecordIntent(in Intent) error {
	err := j.enqueue(&pendingIntent{intent: in, done: make(chan error, 1)})
	if err == nil {
		j.notifyIntent(in)
	}
	return err
}

func (j *Journal) enqueue(pending *pendingIntent) error {
	j.queueMu.Lock()
	if j.closing || j.queue == nil {
		j.queueMu.Unlock()
		return ErrUnavailable
	}
	j.queue <- pending
	j.queueMu.Unlock()
	return <-pending.done
}

func (j *Journal) commitWorker() {
	defer close(j.workerDone)
	for first := range j.queue {
		batch := []*pendingIntent{first}
		closed := false
		if j.options.BatchSize > 1 {
			timer := time.NewTimer(j.options.BatchWindow)
		collect:
			for len(batch) < j.options.BatchSize {
				select {
				case next, ok := <-j.queue:
					if !ok {
						closed = true
						break collect
					}
					batch = append(batch, next)
				case <-timer.C:
					break collect
				}
			}
			timer.Stop()
		}
		j.commitBatch(batch)
		for _, pending := range batch {
			pending.done <- pending.err
		}
		if closed {
			return
		}
	}
}

// Only the worker writes. Each file chunk shares one sync; no successful
// receipt is published until that chunk is durable and its index installed.
func (j *Journal) commitBatch(batch []*pendingIntent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var buffer bytes.Buffer
	type stagedIntent struct {
		pending  *pendingIntent
		location recordLocation
	}
	var staged []stagedIntent
	duplicates := make(map[string]bool, len(batch))
	flush := func() {
		if buffer.Len() == 0 {
			return
		}
		if j.failed || !writeSync(j.writer, buffer.Bytes()) {
			j.failed = true
			for _, item := range staged {
				item.pending.err = ErrUnavailable
			}
		} else {
			for _, item := range staged {
				j.seen[item.pending.intent.AttemptID] = item.location
			}
			j.size += int64(buffer.Len())
		}
		buffer.Reset()
		staged = staged[:0]
	}
	for _, pending := range batch {
		in := pending.intent
		if j.file == nil || j.failed {
			pending.err = ErrUnavailable
			continue
		}
		if pending.outcome == nil && !in.valid() || pending.outcome != nil && (!validID(in.AttemptID) || !pending.outcome.valid()) {
			pending.err = ErrInvalid
			if pending.outcome != nil {
				j.failed = true
			}
			continue
		}
		previous, found := j.seen[in.AttemptID]
		if pending.outcome == nil && found || previous.final || duplicates[in.AttemptID] {
			pending.err = ErrDuplicate
			continue
		}
		r := Record{Intent: in, UnixMilli: time.Now().UnixMilli(), Outcome: pending.outcome}
		if pending.outcome != nil {
			if !found {
				pending.err = ErrInvalid
				j.failed = true
				continue
			}
			original, err := j.readRecord(in.AttemptID, previous)
			if err != nil {
				pending.err = err
				continue
			}
			r.Intent = original.Intent
			if r.UnixMilli < original.UnixMilli {
				r.UnixMilli = original.UnixMilli
			}
		}
		if r.UnixMilli <= 0 {
			pending.err = ErrUnavailable
			continue
		}
		line := lineFor(r)
		if j.size+int64(buffer.Len()+len(line)+len(segmentSeal)) > j.options.SegmentBytes {
			flush()
			if j.failed {
				pending.err = ErrUnavailable
				continue
			}
			if err := j.rotate(); err != nil {
				pending.err = err
				if pending.outcome != nil {
					j.failed = true
				}
				continue
			}
		}
		duplicates[in.AttemptID] = true
		staged = append(staged, stagedIntent{pending: pending, location: recordLocation{offset: j.size + int64(buffer.Len()), length: len(line), segment: j.segment, final: pending.outcome != nil}})
		buffer.Write(line)
	}
	flush()
}

// Lookup returns stored metadata only. A miss is not authorization to resend.
func (j *Journal) Lookup(id string) (Record, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil || j.failed {
		return Record{}, false, ErrUnavailable
	}
	location, ok := j.seen[id]
	if !ok {
		return Record{}, false, nil
	}
	r, err := j.readRecord(id, location)
	return r, err == nil, err
}

// Caller holds mu (or is recovering before publishing the journal).
func (j *Journal) readRecord(id string, location recordLocation) (Record, error) {
	f := j.file
	if location.segment != j.segment {
		if location.segment == 0 {
			f = j.anchor
		} else {
			var err error
			f, err = openSegmentFile(j.dir, segmentName(location.segment), false)
			if err != nil {
				j.failed = true
				return Record{}, err
			}
			defer f.Close()
		}
	}
	line := make([]byte, location.length)
	if _, err := f.ReadAt(line, location.offset); err != nil {
		j.failed = true
		return Record{}, ErrUnavailable
	}
	r, valid := decodeRecord(line)
	if !valid || r.Intent.AttemptID != id {
		j.failed = true
		return Record{}, ErrCorrupt
	}
	return r, nil
}

func (j *Journal) Close() error {
	j.queueMu.Lock()
	if !j.closing {
		j.closing = true
		if j.queue != nil {
			close(j.queue)
		}
	}
	j.queueMu.Unlock()
	if j.workerDone != nil {
		<-j.workerDone
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	err := j.file.Close()
	if j.file != j.anchor && j.anchor.Close() != nil {
		err = ErrUnavailable
	}
	if j.dir.Close() != nil {
		err = ErrUnavailable
	}
	j.file = nil
	if err != nil {
		return ErrUnavailable
	}
	return nil
}
