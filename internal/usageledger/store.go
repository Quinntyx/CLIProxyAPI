package usageledger

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const (
	// DefaultRetentionDays applies when retention-days is unset or not positive.
	DefaultRetentionDays = 30

	// The metadata and lock names avoid .json: auth stores walk the auth directory
	// for *.json files, and the default ledger directory lives inside it.
	metaFileName = "ledger.meta"
	lockFileName = "ledger.lock"
	filePrefix   = "requests-"
	fileSuffix   = ".jsonl"
	dayLayout    = "2006-01-02"
	metaVersion  = 1

	// seqBlock is how many seq values one durable metadata write reserves.
	seqBlock = 1024
	// markInterval spaces the in-memory checkpoints, so a read skips at most this
	// many rows of the file it starts in.
	markInterval = 256
)

var errClosed = errors.New("usage ledger: store is closed")

// Store is an append-only ledger: one JSONL file per UTC day of commit plus a
// metadata file holding the ledger id and the seq reservation.
//
// Seq values are handed out from blocks whose upper bound is fsynced to the
// metadata before use, so a seq is never reused, even when a crash loses rows a
// reader already saw. Commit times never decrease, so the retained rows are always
// a suffix of the ledger and seq order equals file order.
type Store struct {
	mu            sync.Mutex
	dir           string
	retentionDays int
	now           func() time.Time
	meta          ledgerMeta
	nextSeq       uint64
	lastCommit    int64
	files         []*dayFile
	active        *os.File
	// unsynced reports appends not yet synced; reads sync them first.
	unsynced bool
	lock     *os.File
	closed   bool
}

type ledgerMeta struct {
	Version  int    `json:"version"`
	LedgerID string `json:"ledger_id"`
	// ReservedSeq is the highest seq that may have been assigned.
	ReservedSeq uint64 `json:"reserved_seq"`
}

// storedRow is one JSONL line: the served row plus its commit time in Unix
// milliseconds, which drives retention and is never served.
type storedRow struct {
	Row
	CommittedMs int64 `json:"committed_ms"`
}

type dayFile struct {
	day        string
	path       string
	firstSeq   uint64
	lastSeq    uint64
	lastCommit int64
	rows       int
	size       int64
	marks      []checkpoint
	// torn reports a partial line at the end that could not be truncated.
	torn bool
}

type checkpoint struct {
	seq         uint64
	committedMs int64
	offset      int64
}

// Open opens or creates the ledger in dir. now is the clock used for commit times,
// retention and server time; nil means time.Now.
func Open(dir string, retentionDays int, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
		return nil, fmt.Errorf("usage ledger: create %s: %w", dir, errMkdir)
	}
	lock, errLock := lockDir(dir)
	if errLock != nil {
		return nil, errLock
	}
	s := &Store{dir: dir, now: now, lock: lock}
	s.SetRetentionDays(retentionDays)
	if errLoad := s.load(); errLoad != nil {
		s.releaseLock()
		return nil, errLoad
	}
	return s, nil
}

func (s *Store) load() error {
	created, errMeta := s.loadMeta()
	if errMeta != nil {
		return errMeta
	}
	entries, errRead := os.ReadDir(s.dir)
	if errRead != nil {
		return fmt.Errorf("usage ledger: list %s: %w", s.dir, errRead)
	}
	var lastSeq uint64
	for _, entry := range entries {
		day, ok := dayFromFileName(entry.Name())
		if !ok || entry.IsDir() {
			continue
		}
		file, errScan := scanDayFile(filepath.Join(s.dir, entry.Name()), day)
		if errScan != nil {
			return errScan
		}
		s.files = append(s.files, file)
	}
	sort.Slice(s.files, func(i, j int) bool { return s.files[i].day < s.files[j].day })
	for _, file := range s.files {
		lastSeq = max(lastSeq, file.lastSeq)
		s.lastCommit = max(s.lastCommit, file.lastCommit)
	}
	// Everything up to the reservation may have been handed out before a crash.
	s.nextSeq = max(lastSeq, s.meta.ReservedSeq) + 1
	if created {
		if errWrite := s.writeMeta(s.meta); errWrite != nil {
			return errWrite
		}
	}
	s.prune(s.now())
	return nil
}

// LedgerID returns the random id created with the store.
func (s *Store) LedgerID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta.LedgerID
}

// SetRetentionDays changes how long rows are kept after their commit.
func (s *Store) SetRetentionDays(days int) {
	if days <= 0 {
		days = DefaultRetentionDays
	}
	s.mu.Lock()
	s.retentionDays = days
	s.mu.Unlock()
}

// AppendRecord commits one usage record as the next row and returns its seq.
// A failed write still consumes its seq, so a partial line can never collide with
// a later row.
func (s *Store) AppendRecord(record coreusage.Record) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errClosed
	}
	now := s.now()
	if errReserve := s.reserveSeq(); errReserve != nil {
		return 0, errReserve
	}
	file, errFile := s.activeFile(now)
	if errFile != nil {
		return 0, errFile
	}
	committedMs := max(now.UnixMilli(), s.lastCommit)
	row := storedRow{Row: rowFromRecord(record, now), CommittedMs: committedMs}
	row.Seq = s.nextSeq
	s.nextSeq++
	line, errMarshal := json.Marshal(row)
	if errMarshal != nil {
		return 0, fmt.Errorf("usage ledger: encode row: %w", errMarshal)
	}
	line = append(line, '\n')
	if file.torn {
		line = append([]byte{'\n'}, line...)
	}
	offset := file.size
	n, errWrite := s.active.Write(line)
	if errWrite == nil && n < len(line) {
		errWrite = io.ErrShortWrite
	}
	if errWrite != nil {
		if n > 0 {
			s.discardTail(file, offset, n)
		}
		return 0, fmt.Errorf("usage ledger: append to %s: %w", file.path, errWrite)
	}
	file.size += int64(n)
	if file.torn {
		offset++
		file.torn = false
	}
	file.addRow(row.Seq, committedMs, offset)
	s.lastCommit = committedMs
	s.unsynced = true
	return row.Seq, nil
}

// discardTail removes a partial line so the next row starts on a line boundary.
// When truncation fails the next row starts with a newline instead; the partial
// line holds a consumed seq, so it can never collide with a later row.
func (s *Store) discardTail(file *dayFile, offset int64, written int) {
	if errTruncate := s.active.Truncate(offset); errTruncate != nil {
		log.WithError(errTruncate).Errorf("usage ledger: could not discard a partial row in %s", file.path)
		file.size = offset + int64(written)
		file.torn = true
		return
	}
	file.size = offset
}

// reserveSeq durably extends the seq reservation before the next seq is used.
func (s *Store) reserveSeq() error {
	if s.nextSeq <= s.meta.ReservedSeq {
		return nil
	}
	next := s.meta
	next.ReservedSeq = s.nextSeq + seqBlock - 1
	if errWrite := s.writeMeta(next); errWrite != nil {
		return errWrite
	}
	s.meta = next
	return nil
}

// Query returns rows with seq > after in ascending order, scanning at most limit
// retained rows and keeping those whose tag starts with tagPrefix. Reading never
// removes rows, and only rows already synced to disk are returned. Files are read
// from a snapshot taken under the lock, so appends are not held up by the scan.
func (s *Store) Query(after uint64, limit int, tagPrefix string) (Page, error) {
	files, cutoff, page, errSnapshot := s.snapshot(after)
	if errSnapshot != nil {
		return Page{}, errSnapshot
	}
	oldest, errOldest := oldestRetained(files, cutoff)
	if errOldest != nil {
		return Page{}, errOldest
	}
	if oldest == 0 {
		return page, nil
	}
	page.OldestSeq = oldest
	if after == math.MaxUint64 {
		return page, nil
	}
	start := max(after+1, oldest)
	var newest uint64
	for _, file := range files {
		newest = max(newest, file.lastSeq)
	}
	scanned := 0
	for _, file := range files {
		if file.rows == 0 || file.lastSeq < start {
			continue
		}
		done, errScan := file.scan(file.offsetForSeq(start), func(row storedRow) bool {
			if row.Seq < start {
				return true
			}
			scanned++
			page.NextCursor = row.Seq
			if strings.HasPrefix(row.Tag, tagPrefix) {
				page.Requests = append(page.Requests, row.Row)
			}
			if scanned == limit {
				page.HasMore = row.Seq < newest
				return false
			}
			return true
		})
		if errScan != nil {
			return Page{}, errScan
		}
		if done {
			break
		}
	}
	return page, nil
}

// snapshot syncs pending appends, prunes, and copies the file index. Copies stay
// valid without the lock: files only grow past the copied sizes, and a file pruned
// meanwhile reads as empty.
func (s *Store) snapshot(after uint64) ([]dayFile, int64, Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, 0, Page{}, errClosed
	}
	if s.unsynced && s.active != nil {
		if errSync := s.active.Sync(); errSync != nil {
			return nil, 0, Page{}, fmt.Errorf("usage ledger: sync before read: %w", errSync)
		}
		s.unsynced = false
	}
	now := s.now()
	s.prune(now)
	files := make([]dayFile, len(s.files))
	for i, file := range s.files {
		files[i] = *file
	}
	page := Page{
		LedgerID:   s.meta.LedgerID,
		ServerTime: formatTime(now),
		NextCursor: after,
		Requests:   []Row{},
	}
	return files, s.cutoff(now), page, nil
}

// oldestRetained returns the seq of the first row committed at or after cutoff,
// or 0 when no row is retained. It does not rely on prune having succeeded.
func oldestRetained(files []dayFile, cutoff int64) (uint64, error) {
	for _, file := range files {
		if file.rows == 0 || file.lastCommit < cutoff {
			continue
		}
		var oldest uint64
		if _, errScan := file.scan(file.offsetForCommit(cutoff), func(row storedRow) bool {
			if row.CommittedMs < cutoff {
				return true
			}
			oldest = row.Seq
			return false
		}); errScan != nil || oldest != 0 {
			return oldest, errScan
		}
	}
	return 0, nil
}

// Close syncs and closes the active file and releases the directory lock.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	errClose := s.closeActive()
	s.releaseLock()
	return errClose
}

func (s *Store) releaseLock() {
	if s.lock == nil {
		return
	}
	if errClose := s.lock.Close(); errClose != nil {
		log.WithError(errClose).Warn("usage ledger: release lock")
	}
	s.lock = nil
}

func (s *Store) closeActive() error {
	if s.active == nil {
		return nil
	}
	file := s.active
	s.active = nil
	s.unsynced = false
	errSync := file.Sync()
	if errClose := file.Close(); errClose != nil {
		return errClose
	}
	return errSync
}

func (s *Store) cutoff(now time.Time) int64 {
	return now.AddDate(0, 0, -s.retentionDays).UnixMilli()
}

// activeFile returns the file for the current commit day, opening it for append.
// A clock that moved backwards keeps writing the newest file so seq order holds.
func (s *Store) activeFile(now time.Time) (*dayFile, error) {
	day := now.UTC().Format(dayLayout)
	last := s.lastFile()
	if last != nil && last.day >= day {
		if s.active != nil {
			return last, nil
		}
		day = last.day
	}
	if errClose := s.closeActive(); errClose != nil {
		log.WithError(errClose).Warn("usage ledger: close previous day file")
	}
	s.prune(now)
	last = s.lastFile()
	if last == nil || last.day != day {
		last = &dayFile{day: day, path: filepath.Join(s.dir, filePrefix+day+fileSuffix)}
		s.files = append(s.files, last)
	}
	_, errStat := os.Stat(last.path)
	handle, errOpen := os.OpenFile(last.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if errOpen != nil {
		return nil, fmt.Errorf("usage ledger: open %s: %w", last.path, errOpen)
	}
	if errors.Is(errStat, os.ErrNotExist) {
		// The new file's directory entry must be durable before reads serve its rows.
		if errSync := syncDir(s.dir); errSync != nil {
			_ = handle.Close()
			return nil, errSync
		}
	}
	s.active = handle
	return last, nil
}

func (s *Store) lastFile() *dayFile {
	if len(s.files) == 0 {
		return nil
	}
	return s.files[len(s.files)-1]
}

// prune deletes day files whose every row is past retention, and zero-length
// files other than the one open for append. A file with content but no readable
// row is kept for inspection. A file that cannot be deleted stays indexed; reads
// skip it by its commit times.
func (s *Store) prune(now time.Time) {
	cutoff := s.cutoff(now)
	kept := s.files[:0]
	for i, file := range s.files {
		last := i == len(s.files)-1
		expired := file.rows > 0 && file.lastCommit < cutoff
		emptyIdle := file.rows == 0 && file.size == 0 && !(last && s.active != nil)
		if !expired && !emptyIdle {
			kept = append(kept, file)
			continue
		}
		if last {
			if errClose := s.closeActive(); errClose != nil {
				log.WithError(errClose).Warn("usage ledger: close expired day file")
			}
		}
		if errRemove := os.Remove(file.path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.WithError(errRemove).Warnf("usage ledger: prune %s", file.path)
			kept = append(kept, file)
		}
	}
	s.files = kept
}

func (s *Store) loadMeta() (created bool, err error) {
	path := filepath.Join(s.dir, metaFileName)
	raw, errRead := os.ReadFile(path)
	if errors.Is(errRead, os.ErrNotExist) {
		s.meta = ledgerMeta{Version: metaVersion, LedgerID: uuid.NewString()}
		return true, nil
	}
	if errRead != nil {
		return false, fmt.Errorf("usage ledger: read %s: %w", path, errRead)
	}
	if errDecode := json.Unmarshal(raw, &s.meta); errDecode != nil {
		return false, fmt.Errorf("usage ledger: decode %s: %w", path, errDecode)
	}
	if s.meta.Version != metaVersion || s.meta.LedgerID == "" {
		return false, fmt.Errorf("usage ledger: unsupported metadata in %s", path)
	}
	return false, nil
}

// writeMeta durably replaces the metadata file.
func (s *Store) writeMeta(meta ledgerMeta) error {
	raw, errMarshal := json.Marshal(meta)
	if errMarshal != nil {
		return errMarshal
	}
	tmp, errCreate := os.CreateTemp(s.dir, metaFileName+".*.tmp")
	if errCreate != nil {
		return fmt.Errorf("usage ledger: write metadata: %w", errCreate)
	}
	_, errWrite := tmp.Write(raw)
	if errWrite == nil {
		errWrite = tmp.Sync()
	}
	if errClose := tmp.Close(); errWrite == nil {
		errWrite = errClose
	}
	if errWrite == nil {
		errWrite = os.Rename(tmp.Name(), filepath.Join(s.dir, metaFileName))
	}
	if errWrite != nil {
		if errRemove := os.Remove(tmp.Name()); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.WithError(errRemove).Warn("usage ledger: remove temporary metadata")
		}
		return fmt.Errorf("usage ledger: write metadata: %w", errWrite)
	}
	return syncDir(s.dir)
}

// syncDir makes a new or renamed entry in dir durable. Windows cannot sync a
// directory handle and makes entries durable with the file data.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	handle, errOpen := os.Open(dir)
	if errOpen != nil {
		return fmt.Errorf("usage ledger: sync %s: %w", dir, errOpen)
	}
	errSync := handle.Sync()
	if errClose := handle.Close(); errSync == nil {
		errSync = errClose
	}
	if errSync != nil {
		return fmt.Errorf("usage ledger: sync %s: %w", dir, errSync)
	}
	return nil
}

func dayFromFileName(name string) (string, bool) {
	if !strings.HasPrefix(name, filePrefix) || !strings.HasSuffix(name, fileSuffix) {
		return "", false
	}
	day := strings.TrimSuffix(strings.TrimPrefix(name, filePrefix), fileSuffix)
	if _, errParse := time.Parse(dayLayout, day); errParse != nil {
		return "", false
	}
	return day, true
}

// scanDayFile rebuilds the in-memory index of one day file and truncates a torn
// final line left by an interrupted write. Complete lines that do not decode, or
// break seq order, are skipped and left in place.
func scanDayFile(path, day string) (*dayFile, error) {
	file := &dayFile{day: day, path: path}
	handle, errOpen := os.Open(path)
	if errOpen != nil {
		return nil, fmt.Errorf("usage ledger: open %s: %w", path, errOpen)
	}
	reader := bufio.NewReader(handle)
	torn := false
	for {
		line, errLine := reader.ReadBytes('\n')
		if errors.Is(errLine, io.EOF) {
			torn = len(line) > 0
			break
		}
		if errLine != nil {
			_ = handle.Close()
			return nil, fmt.Errorf("usage ledger: read %s: %w", path, errLine)
		}
		offset := file.size
		file.size += int64(len(line))
		var row storedRow
		if json.Unmarshal(line, &row) == nil && row.Seq > file.lastSeq {
			file.addRow(row.Seq, row.CommittedMs, offset)
		}
	}
	if errClose := handle.Close(); errClose != nil {
		return nil, fmt.Errorf("usage ledger: close %s: %w", path, errClose)
	}
	if torn {
		if errTruncate := os.Truncate(path, file.size); errTruncate != nil {
			return nil, fmt.Errorf("usage ledger: truncate torn row in %s: %w", path, errTruncate)
		}
		log.Warnf("usage ledger: discarded a partial row at the end of %s", path)
	}
	return file, nil
}

func (f *dayFile) addRow(seq uint64, committedMs int64, offset int64) {
	if f.rows%markInterval == 0 {
		f.marks = append(f.marks, checkpoint{seq: seq, committedMs: committedMs, offset: offset})
	}
	if f.rows == 0 {
		f.firstSeq = seq
	}
	f.lastSeq = seq
	f.lastCommit = max(f.lastCommit, committedMs)
	f.rows++
}

// offsetForSeq returns the offset of the last checkpoint at or before seq.
func (f *dayFile) offsetForSeq(seq uint64) int64 {
	i := sort.Search(len(f.marks), func(i int) bool { return f.marks[i].seq > seq })
	return f.markOffset(i)
}

// offsetForCommit returns the offset of the last checkpoint committed before cutoff.
func (f *dayFile) offsetForCommit(cutoff int64) int64 {
	i := sort.Search(len(f.marks), func(i int) bool { return f.marks[i].committedMs >= cutoff })
	return f.markOffset(i)
}

func (f *dayFile) markOffset(i int) int64 {
	if i == 0 {
		return 0
	}
	return f.marks[i-1].offset
}

// scan decodes rows from offset in seq order until visit returns false (done=true)
// or the indexed end of the file is reached.
func (f *dayFile) scan(offset int64, visit func(storedRow) bool) (done bool, err error) {
	handle, errOpen := os.Open(f.path)
	if errors.Is(errOpen, os.ErrNotExist) {
		return false, nil
	}
	if errOpen != nil {
		return false, fmt.Errorf("usage ledger: open %s: %w", f.path, errOpen)
	}
	defer func() {
		if errClose := handle.Close(); errClose != nil {
			log.WithError(errClose).Warnf("usage ledger: close %s", f.path)
		}
	}()
	reader := bufio.NewReader(io.NewSectionReader(handle, offset, f.size-offset))
	var previous uint64
	for {
		line, errLine := reader.ReadBytes('\n')
		if errors.Is(errLine, io.EOF) {
			return false, nil
		}
		if errLine != nil {
			return false, fmt.Errorf("usage ledger: read %s: %w", f.path, errLine)
		}
		var row storedRow
		if json.Unmarshal(line, &row) != nil || row.Seq <= previous {
			continue
		}
		previous = row.Seq
		if !visit(row) {
			return true, nil
		}
	}
}
