package usageledger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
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

	// markInterval spaces the in-memory seq-to-offset checkpoints, so a page read
	// skips at most this many rows of the file it starts in.
	markInterval = 256
)

var errClosed = errors.New("usage ledger: store is closed")

// Store is an append-only ledger: one JSONL file per UTC day of commit plus a
// metadata file holding the ledger id and the seq high-water mark. Files are only
// ever appended to, so rows are immutable and seq order equals file order.
type Store struct {
	mu            sync.Mutex
	dir           string
	retentionDays int
	now           func() time.Time
	meta          ledgerMeta
	nextSeq       uint64
	files         []*dayFile
	active        *os.File
	lock          *os.File
	closed        bool
}

type ledgerMeta struct {
	Version  int    `json:"version"`
	LedgerID string `json:"ledger_id"`
	// LastSeq is persisted before files are pruned so seq never repeats.
	LastSeq uint64 `json:"last_seq"`
}

type dayFile struct {
	day      string
	path     string
	firstSeq uint64
	lastSeq  uint64
	rows     int
	size     int64
	marks    []seqOffset
	// torn reports that the file ends inside a line, left by an interrupted write.
	torn bool
}

type seqOffset struct {
	seq    uint64
	offset int64
}

// Open opens or creates the ledger in dir. now is the clock used for commit days,
// pruning and server time; nil means time.Now.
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
	opened := false
	defer func() {
		if !opened {
			s.releaseLock()
		}
	}()

	created, errMeta := s.loadMeta()
	if errMeta != nil {
		return nil, errMeta
	}
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		return nil, fmt.Errorf("usage ledger: list %s: %w", dir, errRead)
	}
	var lastSeq uint64
	for _, entry := range entries {
		day, ok := dayFromFileName(entry.Name())
		if !ok || entry.IsDir() {
			continue
		}
		file, errScan := scanDayFile(filepath.Join(dir, entry.Name()), day)
		if errScan != nil {
			return nil, errScan
		}
		s.files = append(s.files, file)
		lastSeq = max(lastSeq, file.lastSeq)
	}
	sort.Slice(s.files, func(i, j int) bool { return s.files[i].day < s.files[j].day })
	s.nextSeq = max(lastSeq, s.meta.LastSeq) + 1
	if created {
		s.meta.LastSeq = s.nextSeq - 1
		if errWrite := s.writeMeta(); errWrite != nil {
			return nil, errWrite
		}
	}
	s.prune()
	opened = true
	return s, nil
}

// LedgerID returns the random id created with the store.
func (s *Store) LedgerID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta.LedgerID
}

// SetRetentionDays changes how many whole UTC days are kept before the current one.
func (s *Store) SetRetentionDays(days int) {
	if days <= 0 {
		days = DefaultRetentionDays
	}
	s.mu.Lock()
	s.retentionDays = days
	s.mu.Unlock()
}

// AppendRecord commits one usage record as the next row and returns its seq.
func (s *Store) AppendRecord(record coreusage.Record) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errClosed
	}
	now := s.now()
	file, errFile := s.activeFile(now)
	if errFile != nil {
		return 0, errFile
	}
	row := rowFromRecord(record, now)
	row.Seq = s.nextSeq
	line, errMarshal := json.Marshal(row)
	if errMarshal != nil {
		return 0, fmt.Errorf("usage ledger: encode row: %w", errMarshal)
	}
	buf := make([]byte, 0, len(line)+2)
	if file.torn {
		buf = append(buf, '\n')
	}
	offset := file.size + int64(len(buf))
	buf = append(append(buf, line...), '\n')
	n, errWrite := s.active.Write(buf)
	file.size += int64(n)
	if errWrite != nil || n < len(buf) {
		file.torn = file.torn || n > 0
		if errWrite == nil {
			errWrite = io.ErrShortWrite
		}
		return 0, fmt.Errorf("usage ledger: append to %s: %w", file.path, errWrite)
	}
	file.torn = false
	file.addRow(row.Seq, offset)
	s.nextSeq++
	return row.Seq, nil
}

// Query returns rows with seq > after in ascending order, scanning at most limit
// rows and keeping those whose tag starts with tagPrefix. Reading never removes rows.
func (s *Store) Query(after uint64, limit int, tagPrefix string) (Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Page{}, errClosed
	}
	now := s.now()
	s.prune()
	page := Page{
		LedgerID:   s.meta.LedgerID,
		ServerTime: formatTime(now),
		NextCursor: after,
		Requests:   []Row{},
	}
	var newest uint64
	for _, file := range s.files {
		if file.rows == 0 {
			continue
		}
		if page.OldestSeq == 0 {
			page.OldestSeq = file.firstSeq
		}
		newest = file.lastSeq
	}
	scanned := 0
	for _, file := range s.files {
		if file.rows == 0 || file.lastSeq <= after {
			continue
		}
		done, errScan := file.scan(file.offsetFor(after+1), func(row Row) bool {
			if row.Seq <= after {
				return true
			}
			scanned++
			page.NextCursor = row.Seq
			if strings.HasPrefix(row.Tag, tagPrefix) {
				page.Requests = append(page.Requests, row)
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

// Close syncs and closes the active file. Later calls fail with errClosed.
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
	errSync := file.Sync()
	if errClose := file.Close(); errClose != nil {
		return errClose
	}
	return errSync
}

// activeFile returns the file for the current commit day, opening it for append.
// A clock that moved backwards keeps writing the newest file so seq order holds.
func (s *Store) activeFile(now time.Time) (*dayFile, error) {
	day := now.UTC().Format(dayLayout)
	if last := s.lastFile(); last != nil && last.day >= day {
		day = last.day
		if s.active != nil {
			return last, nil
		}
	}
	if errClose := s.closeActive(); errClose != nil {
		log.WithError(errClose).Warn("usage ledger: close previous day file")
	}
	file := s.lastFile()
	if file == nil || file.day != day {
		file = &dayFile{day: day, path: filepath.Join(s.dir, filePrefix+day+fileSuffix)}
		s.files = append(s.files, file)
	}
	handle, errOpen := os.OpenFile(file.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if errOpen != nil {
		return nil, fmt.Errorf("usage ledger: open %s: %w", file.path, errOpen)
	}
	s.active = handle
	s.prune()
	return file, nil
}

func (s *Store) lastFile() *dayFile {
	if len(s.files) == 0 {
		return nil
	}
	return s.files[len(s.files)-1]
}

// prune deletes day files older than the retention window. The seq high-water
// mark is persisted first, so seq stays strictly increasing after every file is gone.
func (s *Store) prune() {
	cutoff := s.now().UTC().AddDate(0, 0, -s.retentionDays).Format(dayLayout)
	expired := 0
	for expired < len(s.files) && s.files[expired].day < cutoff {
		expired++
	}
	if expired == 0 {
		return
	}
	if s.meta.LastSeq < s.nextSeq-1 {
		previous := s.meta.LastSeq
		s.meta.LastSeq = s.nextSeq - 1
		if errWrite := s.writeMeta(); errWrite != nil {
			s.meta.LastSeq = previous
			log.WithError(errWrite).Warn("usage ledger: skip pruning until the seq high-water mark is saved")
			return
		}
	}
	if expired == len(s.files) {
		if errClose := s.closeActive(); errClose != nil {
			log.WithError(errClose).Warn("usage ledger: close expired day file")
		}
	}
	kept := s.files[:0]
	for i, file := range s.files {
		if i < expired {
			if errRemove := os.Remove(file.path); errRemove == nil || errors.Is(errRemove, os.ErrNotExist) {
				continue
			} else {
				log.WithError(errRemove).Warnf("usage ledger: prune %s", file.path)
			}
		}
		kept = append(kept, file)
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

// writeMeta replaces the metadata file atomically.
func (s *Store) writeMeta() error {
	raw, errMarshal := json.Marshal(s.meta)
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
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("usage ledger: write metadata: %w", errWrite)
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

// scanDayFile rebuilds the in-memory index of one day file. Lines that are torn,
// undecodable or out of seq order are skipped, never rewritten.
func scanDayFile(path, day string) (*dayFile, error) {
	file := &dayFile{day: day, path: path}
	handle, errOpen := os.Open(path)
	if errOpen != nil {
		return nil, fmt.Errorf("usage ledger: open %s: %w", path, errOpen)
	}
	defer func() {
		if errClose := handle.Close(); errClose != nil {
			log.WithError(errClose).Warnf("usage ledger: close %s", path)
		}
	}()
	reader := bufio.NewReader(handle)
	for {
		line, errLine := reader.ReadBytes('\n')
		offset := file.size
		file.size += int64(len(line))
		if len(line) > 0 && line[len(line)-1] != '\n' {
			file.torn = true
		} else if seq := gjson.GetBytes(line, "seq").Uint(); seq > file.lastSeq && gjson.ValidBytes(line) {
			file.addRow(seq, offset)
		}
		if errors.Is(errLine, io.EOF) {
			return file, nil
		}
		if errLine != nil {
			return nil, fmt.Errorf("usage ledger: read %s: %w", path, errLine)
		}
	}
}

func (f *dayFile) addRow(seq uint64, offset int64) {
	if f.rows%markInterval == 0 {
		f.marks = append(f.marks, seqOffset{seq: seq, offset: offset})
	}
	if f.rows == 0 {
		f.firstSeq = seq
	}
	f.lastSeq = seq
	f.rows++
}

// offsetFor returns the offset of the last checkpoint at or before seq.
func (f *dayFile) offsetFor(seq uint64) int64 {
	i := sort.Search(len(f.marks), func(i int) bool { return f.marks[i].seq > seq })
	if i == 0 {
		return 0
	}
	return f.marks[i-1].offset
}

// scan decodes rows from offset in seq order until visit returns false (done=true)
// or the indexed end of the file is reached.
func (f *dayFile) scan(offset int64, visit func(Row) bool) (done bool, err error) {
	handle, errOpen := os.Open(f.path)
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
		if len(line) > 0 && line[len(line)-1] == '\n' {
			var row Row
			if json.Unmarshal(bytes.TrimSpace(line), &row) == nil && row.Seq > previous {
				previous = row.Seq
				if !visit(row) {
					return true, nil
				}
			}
		}
		if errors.Is(errLine, io.EOF) {
			return false, nil
		}
		if errLine != nil {
			return false, fmt.Errorf("usage ledger: read %s: %w", f.path, errLine)
		}
	}
}
