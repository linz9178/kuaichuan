package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/linz9178/kuaichuan/internal/config"
)

const (
	KindFile   = "file"
	KindFolder = "folder"
	KindText   = "text"
	KindImage  = "image"

	DirPCToPhone = "pc_to_phone"
	DirPhoneToPC = "phone_to_pc"

	UploadStatusUploading  = "uploading"
	UploadStatusCompleting = "completing"
	UploadStatusCompleted  = "completed"
	UploadStatusPaused     = "paused"
	UploadStatusCancelled  = "cancelled"
	UploadStatusError      = "error"

	defaultChunkBytes    = 4 * 1024 * 1024
	maxChunkBytes        = 16 * 1024 * 1024
	maxTotalChunks       = 1 << 20
	maxItemsKept         = 200
	idleUploadTTL        = 3 * time.Minute
	idleReaperInterval   = 30 * time.Second
	receiptTTL           = 15 * time.Minute
	maxCompletedReceipts = 64
)

// Item represents a file, folder, text snippet, or clipboard image in the relay list.
type Item struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	Direction string     `json:"direction"`
	Name      string     `json:"name"`
	Size      int64      `json:"size"`
	FileCount int        `json:"fileCount,omitempty"`
	MimeType  string     `json:"mimeType,omitempty"`
	Text      string     `json:"text,omitempty"`
	LocalPath   string     `json:"localPath,omitempty"`
	ManagedFile bool       `json:"managedFile,omitempty"`
	SHA256      string     `json:"sha256,omitempty"`
	Picked      bool       `json:"picked"`
	PickedAt    *time.Time `json:"pickedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
}

// PublicCopy strips local filesystem path details before exposing to the mobile API.
func (i Item) PublicCopy() Item {
	i.LocalPath = ""
	i.ManagedFile = false
	return i
}

// UploadProgress tracks an in-progress or recently finished chunked upload.
type UploadProgress struct {
	UploadID       string  `json:"uploadId"`
	Filename       string  `json:"filename"`
	TotalBytes     int64   `json:"totalBytes"`
	ReceivedBytes  int64   `json:"receivedBytes"`
	ChunkSize      int     `json:"chunkSize"`
	TotalChunks    int     `json:"totalChunks"`
	ReceivedChunks int     `json:"receivedChunks"`
	SpeedBps       float64 `json:"speedBps"`
	Status         string  `json:"status"`
}

// InitUploadRequest describes a file to upload from phone to PC.
type InitUploadRequest struct {
	ClientID     string `json:"clientId"`
	AttemptID    string `json:"attemptId,omitempty"`
	Fingerprint  string `json:"fingerprint,omitempty"`
	Filename     string `json:"filename"`
	Size         int64  `json:"size"`
	LastModified int64  `json:"lastModified"`
	ChunkSize    int    `json:"chunkSize"`
	MimeType     string `json:"mimeType"`
}

// InitUploadResponse reports the deterministic upload session and already-present chunks.
type InitUploadResponse struct {
	UploadID       string `json:"uploadId"`
	Filename       string `json:"filename"`
	ChunkSize      int    `json:"chunkSize"`
	TotalChunks    int    `json:"totalChunks"`
	UploadedChunks []int  `json:"uploadedChunks"`
	CompletedItem  *Item  `json:"completedItem,omitempty"`
}

// Event is emitted whenever items or upload progress change.
type Event struct {
	Type    string          `json:"type"`
	Version uint64          `json:"version,omitempty"`
	Item    *Item           `json:"item,omitempty"`
	ItemID  string          `json:"itemId,omitempty"`
	Upload  *UploadProgress `json:"upload,omitempty"`
}

type uploadMeta struct {
	UploadID     string `json:"uploadId"`
	Filename     string `json:"filename"`
	TotalBytes   int64  `json:"totalBytes"`
	ChunkSize    int    `json:"chunkSize"`
	TotalChunks  int    `json:"totalChunks"`
	MimeType     string `json:"mimeType"`
	DoneChunks   []int  `json:"doneChunks"`
	LastModified int64  `json:"lastModified"`
}

type activeUpload struct {
	mu            sync.Mutex
	cond          *sync.Cond
	inFlight      int
	attemptID     string
	meta          uploadMeta
	done          []bool
	chunkBusy     []bool
	receivedCount int
	receivedBytes int64
	partFile      *os.File
	partPath      string
	metaPath      string
	lastUpdate    time.Time
	lastActivity  time.Time
	speedBps      float64
	status        string
	metaDirty     bool
}

type completedReceipt struct {
	item      Item
	expiresAt time.Time
}

type uploadKeyLock struct {
	mu   sync.Mutex
	refs int
}

// Store manages transfer items, persistent history, and concurrent resumable uploads.
type Store struct {
	mu                sync.RWMutex
	destMu            sync.Mutex
	receiveDir        string
	indexPath         string
	items             []Item
	itemsVersion      uint64
	uploads           map[string]*activeUpload
	keyLocks          map[string]*uploadKeyLock
	completedReceipts map[string]completedReceipt
	onEvent           func(Event)

	idleTTL    time.Duration
	reaperStop chan struct{}
	reaperOnce sync.Once
	reaperWG   sync.WaitGroup
}

// NewStore creates a Store rooted at receiveDir and loads persisted transfer history from receiveDir.
func NewStore(receiveDir string, onEvent func(Event)) (*Store, error) {
	return NewStoreWithIndex(receiveDir, "", onEvent)
}

// NewStoreWithIndex creates a Store whose transfer history is persisted at indexPath (migrating legacy
// <receiveDir>/.kuaichuan_items.json once if indexPath does not yet exist). If indexPath is empty,
// history stays inside receiveDir (used by isolated unit tests).
func NewStoreWithIndex(receiveDir, indexPath string, onEvent func(Event)) (*Store, error) {
	if err := config.EnsureReceiveDir(receiveDir); err != nil {
		return nil, err
	}
	indexPath = strings.TrimSpace(indexPath)
	s := &Store{
		receiveDir:        receiveDir,
		indexPath:         indexPath,
		uploads:           make(map[string]*activeUpload),
		keyLocks:          make(map[string]*uploadKeyLock),
		completedReceipts: make(map[string]completedReceipt),
		onEvent:           onEvent,
		idleTTL:           idleUploadTTL,
		reaperStop:        make(chan struct{}),
	}
	s.loadItems()
	cleanStaleTempFiles(receiveDir, 7*24*time.Hour)
	s.startIdleReaper(idleReaperInterval)
	return s, nil
}

func (s *Store) startIdleReaper(interval time.Duration) {
	if interval <= 0 {
		return
	}
	s.reaperWG.Add(1)
	go func() {
		defer s.reaperWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.reaperStop:
				return
			case now := <-ticker.C:
				s.reapIdleUploads(now)
			}
		}
	}()
}

func (s *Store) reapIdleUploads(now time.Time) {
	s.mu.RLock()
	ttl := s.idleTTL
	type cand struct {
		id string
		au *activeUpload
	}
	var cands []cand
	for id, au := range s.uploads {
		cands = append(cands, cand{id: id, au: au})
	}
	s.mu.RUnlock()

	if ttl <= 0 {
		return
	}

	for _, c := range cands {
		au := c.au
		au.mu.Lock()
		if au.status != UploadStatusUploading || au.inFlight > 0 || now.Sub(au.lastActivity) < ttl {
			au.mu.Unlock()
			continue
		}
		_ = au.saveMetaLocked()
		if au.partFile != nil {
			_ = au.partFile.Sync()
			_ = au.partFile.Close()
			au.partFile = nil
		}
		au.status = UploadStatusPaused
		prog := au.snapshotLocked()
		au.mu.Unlock()

		s.mu.Lock()
		if s.uploads[c.id] == au {
			delete(s.uploads, c.id)
		}
		s.mu.Unlock()

		s.emit(Event{Type: "upload_progress", Upload: &prog})
	}
}

func (s *Store) acquireUploadKey(uploadID string) func() {
	s.mu.Lock()
	kl := s.keyLocks[uploadID]
	if kl == nil {
		kl = &uploadKeyLock{}
		s.keyLocks[uploadID] = kl
	}
	kl.refs++
	s.mu.Unlock()

	kl.mu.Lock()
	return func() {
		kl.mu.Unlock()
		s.mu.Lock()
		kl.refs--
		if kl.refs == 0 && s.keyLocks[uploadID] == kl {
			delete(s.keyLocks, uploadID)
		}
		s.mu.Unlock()
	}
}

// Close stops background reapers and closes any open temporary upload file handles cleanly.
func (s *Store) Close() {
	s.reaperOnce.Do(func() {
		if s.reaperStop != nil {
			close(s.reaperStop)
		}
	})
	s.reaperWG.Wait()

	s.mu.RLock()
	ups := make([]*activeUpload, 0, len(s.uploads))
	for _, u := range s.uploads {
		ups = append(ups, u)
	}
	s.mu.RUnlock()

	for _, u := range ups {
		u.mu.Lock()
		if u.status == UploadStatusUploading {
			u.status = UploadStatusError
		}
		if u.cond != nil {
			u.cond.Broadcast()
		}
		for u.inFlight > 0 && u.cond != nil {
			u.cond.Wait()
		}
		if u.metaDirty {
			_ = u.saveMetaLocked()
		}
		if u.partFile != nil {
			_ = u.partFile.Sync()
			_ = u.partFile.Close()
			u.partFile = nil
		}
		u.mu.Unlock()
	}
}

// ReceiveDir returns the current storage directory.
func (s *Store) ReceiveDir() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.receiveDir
}

// SetReceiveDir switches the storage directory for future received files and index persistence.
func (s *Store) SetReceiveDir(dir string) error {
	if err := config.EnsureReceiveDir(dir); err != nil {
		return err
	}
	s.mu.Lock()
	s.receiveDir = dir
	err := s.saveItemsLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	cleanStaleTempFiles(dir, 7*24*time.Hour)
	return nil
}

// Items returns a copy of all items ordered newest-first.
func (s *Store) Items() []Item {
	items, _ := s.ItemsWithVersion()
	return items
}

// ItemsWithVersion returns a consistent snapshot of items and the monotonic itemsVersion counter.
func (s *Store) ItemsWithVersion() ([]Item, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Item, len(s.items))
	copy(out, s.items)
	return out, s.itemsVersion
}

// PublicItems returns items with local disk paths redacted for the phone API.
func (s *Store) PublicItems() []Item {
	items, _ := s.PublicItemsWithVersion()
	return items
}

// PublicItemsWithVersion returns redacted items paired with the monotonic itemsVersion counter.
func (s *Store) PublicItemsWithVersion() ([]Item, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Item, len(s.items))
	for i, it := range s.items {
		out[i] = it.PublicCopy()
	}
	return out, s.itemsVersion
}

// GetItem looks up an item by ID.
func (s *Store) GetItem(id string) (Item, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, it := range s.items {
		if it.ID == id {
			return it, true
		}
	}
	return Item{}, false
}

// Uploads returns snapshots of currently active uploads.
func (s *Store) Uploads() []UploadProgress {
	s.mu.RLock()
	ups := make([]*activeUpload, 0, len(s.uploads))
	for _, u := range s.uploads {
		ups = append(ups, u)
	}
	s.mu.RUnlock()

	out := make([]UploadProgress, 0, len(ups))
	for _, u := range ups {
		u.mu.Lock()
		out = append(out, u.snapshotLocked())
		u.mu.Unlock()
	}
	return out
}

// AddText adds a text snippet item to the relay list.
func (s *Store) AddText(text, direction string) (Item, error) {
	if strings.TrimSpace(text) == "" {
		return Item{}, errors.New("text cannot be empty")
	}
	if direction == "" {
		direction = DirPCToPhone
	}
	sum := sha256.Sum256([]byte(text))
	it := Item{
		ID:        newID(),
		Kind:      KindText,
		Direction: direction,
		Name:      summarizeText(text),
		Size:      int64(len(text)),
		MimeType:  "text/plain; charset=utf-8",
		Text:      text,
		SHA256:    hex.EncodeToString(sum[:]),
		CreatedAt: time.Now(),
	}
	s.prependItem(it)
	return it, nil
}

// AddImageBytes stores raw image bytes in <receiveDir>/clips and adds an image item.
func (s *Store) AddImageBytes(filename, mimeType string, data []byte, direction string) (Item, error) {
	if len(data) == 0 {
		return Item{}, errors.New("image data cannot be empty")
	}
	if direction == "" {
		direction = DirPCToPhone
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	ext := imageExtForMime(mimeType)
	safe := SanitizeFilename(filename)
	if safe == "unnamed_file" {
		safe = "clip_" + time.Now().Format("20060102_150405") + ext
	} else if filepath.Ext(safe) == "" {
		safe += ext
	}

	s.mu.RLock()
	clipsDir := filepath.Join(s.receiveDir, "clips")
	s.mu.RUnlock()
	if err := os.MkdirAll(clipsDir, 0o755); err != nil {
		return Item{}, err
	}

	s.destMu.Lock()
	outFile, dest, createErr := createUniqueFileExclusive(clipsDir, safe)
	s.destMu.Unlock()
	if createErr != nil {
		return Item{}, createErr
	}
	_, writeErr := outFile.Write(data)
	closeErr := outFile.Close()
	if writeErr != nil {
		_ = os.Remove(dest)
		return Item{}, writeErr
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return Item{}, closeErr
	}
	sum := sha256.Sum256(data)
	it := Item{
		ID:          newID(),
		Kind:        KindImage,
		Direction:   direction,
		Name:        filepath.Base(dest),
		Size:        int64(len(data)),
		MimeType:    mimeType,
		LocalPath:   dest,
		ManagedFile: true,
		SHA256:      hex.EncodeToString(sum[:]),
		CreatedAt:   time.Now(),
	}
	s.prependItem(it)
	return it, nil
}

// AddLocalPath registers a local PC file or directory without copying it.
func (s *Store) AddLocalPath(path, direction string) (Item, error) {
	absPath, err := filepath.Abs(strings.TrimSpace(path))
	if err != nil {
		return Item{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return Item{}, err
	}
	if direction == "" {
		direction = DirPCToPhone
	}

	if info.IsDir() {
		count, totalBytes, err := measureFolder(absPath)
		if err != nil {
			return Item{}, err
		}
		it := Item{
			ID:        newID(),
			Kind:      KindFolder,
			Direction: direction,
			Name:      filepath.Base(absPath),
			Size:      totalBytes,
			FileCount: count,
			MimeType:  "application/zip",
			LocalPath: absPath,
			CreatedAt: time.Now(),
		}
		s.replaceOrPrependLocalPath(it)
		return it, nil
	}

	mimeType := detectFileMime(absPath)
	kind := KindFile
	if strings.HasPrefix(mimeType, "image/") {
		kind = KindImage
	}
	it := Item{
		ID:        newID(),
		Kind:      kind,
		Direction: direction,
		Name:      filepath.Base(absPath),
		Size:      info.Size(),
		MimeType:  mimeType,
		LocalPath: absPath,
		CreatedAt: time.Now(),
	}
	s.replaceOrPrependLocalPath(it)
	return it, nil
}

// DeleteItem removes an item from history, optionally deleting received files inside ReceiveDir.
func (s *Store) DeleteItem(id string, deleteFromDisk bool) bool {
	s.mu.Lock()
	idx := -1
	var target Item
	for i, it := range s.items {
		if it.ID == id {
			idx = i
			target = it
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return false
	}
	s.items = append(s.items[:idx], s.items[idx+1:]...)
	recvDir := s.receiveDir
	ver := s.nextVersionLocked()
	_ = s.saveItemsLocked()
	s.mu.Unlock()

	if deleteFromDisk && target.ManagedFile && target.LocalPath != "" && target.Kind != KindFolder && isRealSubPath(recvDir, target.LocalPath) {
		_ = os.Remove(target.LocalPath)
	}
	s.emit(Event{Type: "item_deleted", Version: ver, ItemID: id})
	return true
}

// ClearItems removes all history entries (never deletes user files on disk).
func (s *Store) ClearItems() {
	s.mu.Lock()
	s.items = nil
	ver := s.nextVersionLocked()
	_ = s.saveItemsLocked()
	s.mu.Unlock()
	s.emit(Event{Type: "items_cleared", Version: ver})
}

// MarkPicked marks a single item as picked up by the receiving device and emits item_updated.
func (s *Store) MarkPicked(id string) (Item, bool) {
	s.mu.Lock()
	var updated Item
	var ver uint64
	found := false
	for i := range s.items {
		if s.items[i].ID == id {
			now := time.Now()
			if !s.items[i].Picked {
				s.items[i].Picked = true
				s.items[i].PickedAt = &now
				ver = s.nextVersionLocked()
				_ = s.saveItemsLocked()
			} else {
				ver = s.itemsVersion
			}
			updated = s.items[i]
			found = true
			break
		}
	}
	s.mu.Unlock()
	if found {
		s.emit(Event{Type: "item_updated", Version: ver, Item: &updated})
	}
	return updated, found
}

// MarkMultiplePicked marks multiple items as picked up in one pass.
func (s *Store) MarkMultiplePicked(ids []string) {
	if len(ids) == 0 {
		return
	}
	idSet := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		idSet[id] = struct{}{}
	}
	now := time.Now()
	var updatedList []Item
	var ver uint64

	s.mu.Lock()
	changed := false
	for i := range s.items {
		if _, ok := idSet[s.items[i].ID]; ok && !s.items[i].Picked {
			s.items[i].Picked = true
			s.items[i].PickedAt = &now
			updatedList = append(updatedList, s.items[i])
			changed = true
		}
	}
	if changed {
		ver = s.nextVersionLocked()
		_ = s.saveItemsLocked()
	}
	s.mu.Unlock()

	for i := range updatedList {
		it := updatedList[i]
		s.emit(Event{Type: "item_updated", Version: ver, Item: &it})
	}
}

// PendingPCToPhoneFiles returns all unpicked pc_to_phone file, image, and folder items.
func (s *Store) PendingPCToPhoneFiles() []Item {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Item
	for _, it := range s.items {
		if it.Direction == DirPCToPhone && !it.Picked && (it.Kind == KindFile || it.Kind == KindImage || it.Kind == KindFolder) {
			out = append(out, it)
		}
	}
	return out
}

// InitUpload creates or resumes a chunked upload session for a file sent from the phone.
func (s *Store) InitUpload(req InitUploadRequest) (InitUploadResponse, error) {
	if req.Size < 0 {
		return InitUploadResponse{}, errors.New("invalid file size")
	}
	safeName := SanitizeFilename(req.Filename)
	chunkSize := req.ChunkSize
	if chunkSize <= 0 || chunkSize > maxChunkBytes {
		chunkSize = defaultChunkBytes
	}
	totalChunks := 0
	if req.Size > 0 {
		chunks64 := (req.Size-1)/int64(chunkSize) + 1
		if chunks64 <= 0 || chunks64 > maxTotalChunks {
			return InitUploadResponse{}, errors.New("file exceeds maximum supported chunk count")
		}
		totalChunks = int(chunks64)
	}

	rawKey := fmt.Sprintf("%s|%s|%d|%d|%d|%s", strings.TrimSpace(req.ClientID), safeName, req.Size, req.LastModified, chunkSize, strings.TrimSpace(req.Fingerprint))
	sum := sha256.Sum256([]byte(rawKey))
	uploadID := hex.EncodeToString(sum[:])[:24]

	attemptID := strings.TrimSpace(req.AttemptID)
	if attemptID != "" {
		now := time.Now()
		s.mu.Lock()
		for k, rec := range s.completedReceipts {
			if now.After(rec.expiresAt) {
				delete(s.completedReceipts, k)
			}
		}
		if rec, ok := s.completedReceipts[attemptID]; ok {
			itCopy := rec.item
			s.mu.Unlock()
			return InitUploadResponse{
				UploadID:      uploadID,
				Filename:      itCopy.Name,
				ChunkSize:     chunkSize,
				TotalChunks:   totalChunks,
				CompletedItem: &itCopy,
			}, nil
		}
		s.mu.Unlock()
	}

	releaseKey := s.acquireUploadKey(uploadID)
	defer releaseKey()

	s.mu.RLock()
	recvDir := s.receiveDir
	existing := s.uploads[uploadID]
	s.mu.RUnlock()

	if existing != nil {
		existing.mu.Lock()
		st := existing.status
		if st == UploadStatusUploading {
			if attemptID != "" {
				existing.attemptID = attemptID
			}
			existing.lastActivity = time.Now()
			resp := InitUploadResponse{
				UploadID:       uploadID,
				Filename:       existing.meta.Filename,
				ChunkSize:      existing.meta.ChunkSize,
				TotalChunks:    existing.meta.TotalChunks,
				UploadedChunks: collectDone(existing.done),
			}
			existing.mu.Unlock()
			return resp, nil
		}
		existing.mu.Unlock()
		if st == UploadStatusCompleting {
			return InitUploadResponse{}, errors.New("upload session is currently finalizing")
		}
		// Terminal/paused session already closed temp file; clear stale slot safely.
		s.mu.Lock()
		if s.uploads[uploadID] == existing {
			delete(s.uploads, uploadID)
		}
		s.mu.Unlock()
	}

	tmpDir := filepath.Join(recvDir, ".kuaichuan_tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return InitUploadResponse{}, err
	}
	partPath := filepath.Join(tmpDir, uploadID+".part")
	metaPath := filepath.Join(tmpDir, uploadID+".json")

	meta := uploadMeta{
		UploadID:     uploadID,
		Filename:     safeName,
		TotalBytes:   req.Size,
		ChunkSize:    chunkSize,
		TotalChunks:  totalChunks,
		MimeType:     req.MimeType,
		LastModified: req.LastModified,
	}
	done := make([]bool, totalChunks)
	var receivedBytes int64
	var receivedCount int

	// Resume from persisted metadata only for chunks whose byte range actually exists inside .part.
	if rawMeta, err := os.ReadFile(metaPath); err == nil {
		var saved uploadMeta
		if json.Unmarshal(rawMeta, &saved) == nil &&
			saved.TotalBytes == req.Size &&
			saved.ChunkSize == chunkSize &&
			saved.TotalChunks == totalChunks {
			if st, statErr := os.Stat(partPath); statErr == nil && st.Size() <= req.Size {
				partSize := st.Size()
				for _, idx := range saved.DoneChunks {
					if idx < 0 || idx >= totalChunks || done[idx] {
						continue
					}
					chunkLen := expectedChunkLen(req.Size, chunkSize, totalChunks, idx)
					chunkEnd := int64(idx)*int64(chunkSize) + chunkLen
					if chunkEnd > partSize {
						continue
					}
					done[idx] = true
					receivedCount++
					receivedBytes += chunkLen
				}
				meta.DoneChunks = collectDone(done)
			}
		}
	}

	partFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return InitUploadResponse{}, err
	}

	now := time.Now()
	au := &activeUpload{
		attemptID:     attemptID,
		meta:          meta,
		done:          done,
		chunkBusy:     make([]bool, totalChunks),
		receivedCount: receivedCount,
		receivedBytes: receivedBytes,
		partFile:      partFile,
		partPath:      partPath,
		metaPath:      metaPath,
		lastUpdate:    now,
		lastActivity:  now,
		status:        UploadStatusUploading,
	}
	au.cond = sync.NewCond(&au.mu)
	if err := au.saveMetaLocked(); err != nil {
		_ = partFile.Close()
		return InitUploadResponse{}, err
	}

	// Capture response and progress snapshot before publishing au into s.uploads to prevent data races.
	prog := au.snapshotLocked()
	uploaded := collectDone(done)

	s.mu.Lock()
	s.uploads[uploadID] = au
	s.mu.Unlock()

	s.emit(Event{Type: "upload_progress", Upload: &prog})

	return InitUploadResponse{
		UploadID:       uploadID,
		Filename:       safeName,
		ChunkSize:      chunkSize,
		TotalChunks:    totalChunks,
		UploadedChunks: uploaded,
	}, nil
}

// WriteChunk writes one chunk at its exact offset; safe for concurrent out-of-order calls and idempotent for completed chunks.
func (s *Store) WriteChunk(uploadID string, index int, data []byte) (UploadProgress, error) {
	s.mu.RLock()
	au := s.uploads[uploadID]
	s.mu.RUnlock()
	if au == nil {
		return UploadProgress{}, errors.New("upload session not found")
	}

	au.mu.Lock()
	if index < 0 || index >= au.meta.TotalChunks {
		au.mu.Unlock()
		return UploadProgress{}, fmt.Errorf("chunk index %d out of range [0, %d)", index, au.meta.TotalChunks)
	}
	for au.status == UploadStatusUploading && au.chunkBusy[index] && au.cond != nil {
		au.cond.Wait()
	}
	if au.status != UploadStatusUploading || au.partFile == nil {
		au.mu.Unlock()
		return UploadProgress{}, errors.New("upload session is not active")
	}
	if au.done[index] {
		au.lastActivity = time.Now()
		if au.metaDirty {
			if err := au.saveMetaLocked(); err == nil {
				au.metaDirty = false
			}
		}
		prog := au.snapshotLocked()
		au.mu.Unlock()
		return prog, nil
	}
	expected := expectedChunkLen(au.meta.TotalBytes, au.meta.ChunkSize, au.meta.TotalChunks, index)
	if int64(len(data)) != expected {
		au.mu.Unlock()
		return UploadProgress{}, fmt.Errorf("chunk %d length mismatch: got %d want %d", index, len(data), expected)
	}
	offset := int64(index) * int64(au.meta.ChunkSize)
	pf := au.partFile
	au.chunkBusy[index] = true
	au.inFlight++
	au.lastActivity = time.Now()
	au.mu.Unlock()

	// WriteAt is thread-safe on distinct file offsets on Windows and POSIX.
	_, writeErr := pf.WriteAt(data, offset)

	au.mu.Lock()
	au.chunkBusy[index] = false
	au.inFlight--
	if au.cond != nil {
		au.cond.Broadcast()
	}
	if writeErr != nil {
		au.mu.Unlock()
		return UploadProgress{}, writeErr
	}
	if au.status != UploadStatusUploading || au.partFile == nil {
		au.mu.Unlock()
		return UploadProgress{}, errors.New("upload session is not active")
	}
	if !au.done[index] {
		au.done[index] = true
		au.receivedCount++
		au.receivedBytes += int64(len(data))
		au.meta.DoneChunks = append(au.meta.DoneChunks, index)
	}
	now := time.Now()
	au.lastActivity = now
	dt := now.Sub(au.lastUpdate).Seconds()
	if dt > 0.005 {
		inst := float64(len(data)) / dt
		if au.speedBps <= 0 {
			au.speedBps = inst
		} else {
			au.speedBps = 0.35*inst + 0.65*au.speedBps
		}
		au.lastUpdate = now
	}
	if err := au.saveMetaLocked(); err != nil {
		au.metaDirty = true
	} else {
		au.metaDirty = false
	}
	prog := au.snapshotLocked()
	au.mu.Unlock()

	s.emit(Event{Type: "upload_progress", Upload: &prog})
	return prog, nil
}

// CompleteUpload verifies all chunks, computes SHA-256, moves the file to ReceiveDir, and adds an Item.
func (s *Store) CompleteUpload(uploadID string) (Item, error) {
	s.mu.RLock()
	au := s.uploads[uploadID]
	recvDir := s.receiveDir
	s.mu.RUnlock()
	if au == nil {
		return Item{}, errors.New("upload session not found")
	}

	au.mu.Lock()
	if au.status != UploadStatusUploading {
		au.mu.Unlock()
		return Item{}, errors.New("upload session is not active")
	}
	if au.receivedCount != au.meta.TotalChunks {
		rec := au.receivedCount
		tot := au.meta.TotalChunks
		au.mu.Unlock()
		return Item{}, fmt.Errorf("incomplete upload: %d/%d chunks received", rec, tot)
	}
	// Irreversibly claim commit ownership so CancelUpload / WriteChunk cannot race with finalization.
	au.status = UploadStatusCompleting
	for au.inFlight > 0 && au.cond != nil {
		au.cond.Wait()
	}

	failComplete := func(err error, locked bool) (Item, error) {
		if !locked {
			au.mu.Lock()
		}
		if au.partFile != nil {
			_ = au.partFile.Close()
			au.partFile = nil
		}
		au.status = UploadStatusError
		prog := au.snapshotLocked()
		au.mu.Unlock()

		s.mu.Lock()
		if s.uploads[uploadID] == au {
			delete(s.uploads, uploadID)
		}
		s.mu.Unlock()
		s.emit(Event{Type: "upload_progress", Upload: &prog})
		return Item{}, err
	}

	if au.partFile != nil {
		fi, statErr := au.partFile.Stat()
		if statErr != nil {
			return failComplete(statErr, true)
		}
		if fi.Size() < au.meta.TotalBytes {
			return failComplete(fmt.Errorf("incomplete temporary file: %d/%d bytes on disk", fi.Size(), au.meta.TotalBytes), true)
		}
		if fi.Size() > au.meta.TotalBytes {
			if err := au.partFile.Truncate(au.meta.TotalBytes); err != nil {
				return failComplete(err, true)
			}
		}
		if err := au.partFile.Sync(); err != nil {
			return failComplete(err, true)
		}
		if err := au.partFile.Close(); err != nil {
			au.partFile = nil
			return failComplete(err, true)
		}
		au.partFile = nil
	}
	partPath := au.partPath
	metaPath := au.metaPath
	filename := au.meta.Filename
	mimeType := au.meta.MimeType
	totalBytes := au.meta.TotalBytes
	attemptID := au.attemptID
	au.mu.Unlock()

	hashHex, err := hashFileSHA256(partPath)
	if err != nil {
		return failComplete(err, false)
	}

	dest, moveErr := s.moveToUniqueDest(partPath, recvDir, filename)
	if moveErr != nil {
		return failComplete(moveErr, false)
	}
	_ = os.Remove(metaPath)

	if mimeType == "" {
		mimeType = detectFileMime(dest)
	}
	kind := KindFile
	if strings.HasPrefix(mimeType, "image/") {
		kind = KindImage
	}

	au.mu.Lock()
	au.status = UploadStatusCompleted
	prog := au.snapshotLocked()
	au.mu.Unlock()

	it := Item{
		ID:          newID(),
		Kind:        kind,
		Direction:   DirPhoneToPC,
		Name:        filepath.Base(dest),
		Size:        totalBytes,
		MimeType:    mimeType,
		LocalPath:   dest,
		ManagedFile: true,
		SHA256:      hashHex,
		CreatedAt:   time.Now(),
	}

	s.mu.Lock()
	if s.uploads[uploadID] == au {
		delete(s.uploads, uploadID)
	}
	if attemptID != "" {
		s.recordReceiptLocked(attemptID, it)
	}
	s.mu.Unlock()

	s.emit(Event{Type: "upload_progress", Upload: &prog})
	s.prependItem(it)
	return it, nil
}

func (s *Store) recordReceiptLocked(attemptID string, it Item) {
	now := time.Now()
	for k, rec := range s.completedReceipts {
		if now.After(rec.expiresAt) {
			delete(s.completedReceipts, k)
		}
	}
	if len(s.completedReceipts) >= maxCompletedReceipts {
		var oldestKey string
		var oldestAt time.Time
		for k, rec := range s.completedReceipts {
			if oldestKey == "" || rec.expiresAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = rec.expiresAt
			}
		}
		if oldestKey != "" {
			delete(s.completedReceipts, oldestKey)
		}
	}
	s.completedReceipts[attemptID] = completedReceipt{
		item:      it,
		expiresAt: now.Add(receiptTTL),
	}
}

// CancelUpload aborts an in-progress upload and removes temporary files.
func (s *Store) CancelUpload(uploadID string) error {
	releaseKey := s.acquireUploadKey(uploadID)
	defer releaseKey()

	s.mu.RLock()
	au := s.uploads[uploadID]
	s.mu.RUnlock()
	if au == nil {
		return nil
	}

	au.mu.Lock()
	if au.status != UploadStatusUploading {
		st := au.status
		au.mu.Unlock()
		if st == UploadStatusCompleting || st == UploadStatusCompleted {
			return errors.New("upload already finalizing or completed")
		}
		return nil
	}
	au.status = UploadStatusCancelled
	for au.inFlight > 0 && au.cond != nil {
		au.cond.Wait()
	}
	if au.partFile != nil {
		_ = au.partFile.Close()
		au.partFile = nil
	}
	_ = os.Remove(au.partPath)
	_ = os.Remove(au.metaPath)
	prog := au.snapshotLocked()
	au.mu.Unlock()

	s.mu.Lock()
	if s.uploads[uploadID] == au {
		delete(s.uploads, uploadID)
	}
	s.mu.Unlock()

	s.emit(Event{Type: "upload_progress", Upload: &prog})
	return nil
}

func (s *Store) replaceOrPrependLocalPath(it Item) {
	var removedIDs []string
	s.mu.Lock()
	if it.Direction == DirPCToPhone && it.LocalPath != "" {
		cleanTarget := filepath.Clean(it.LocalPath)
		kept := s.items[:0]
		for _, existing := range s.items {
			if existing.Direction == DirPCToPhone && existing.LocalPath != "" &&
				strings.EqualFold(filepath.Clean(existing.LocalPath), cleanTarget) {
				removedIDs = append(removedIDs, existing.ID)
				continue
			}
			kept = append(kept, existing)
		}
		s.items = kept
	}
	s.items = append([]Item{it}, s.items...)
	if len(s.items) > maxItemsKept {
		for _, evicted := range s.items[maxItemsKept:] {
			removedIDs = append(removedIDs, evicted.ID)
		}
		s.items = append([]Item(nil), s.items[:maxItemsKept]...)
	}
	ver := s.nextVersionLocked()
	_ = s.saveItemsLocked()
	s.mu.Unlock()

	for _, oldID := range removedIDs {
		s.emit(Event{Type: "item_deleted", Version: ver, ItemID: oldID})
	}
	s.emit(Event{Type: "item_added", Version: ver, Item: &it})
}

func cleanStaleTempFiles(receiveDir string, maxAge time.Duration) {
	tmpDir := filepath.Join(receiveDir, ".kuaichuan_tmp")
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(tmpDir, entry.Name()))
		}
	}
}

func (s *Store) prependItem(it Item) {
	var evictedIDs []string
	s.mu.Lock()
	s.items = append([]Item{it}, s.items...)
	if len(s.items) > maxItemsKept {
		for _, evicted := range s.items[maxItemsKept:] {
			evictedIDs = append(evictedIDs, evicted.ID)
		}
		s.items = append([]Item(nil), s.items[:maxItemsKept]...)
	}
	ver := s.nextVersionLocked()
	_ = s.saveItemsLocked()
	s.mu.Unlock()

	for _, oldID := range evictedIDs {
		s.emit(Event{Type: "item_deleted", Version: ver, ItemID: oldID})
	}
	s.emit(Event{Type: "item_added", Version: ver, Item: &it})
}

func (s *Store) nextVersionLocked() uint64 {
	s.itemsVersion++
	return s.itemsVersion
}

func (s *Store) emit(evt Event) {
	if s.onEvent != nil {
		s.onEvent(evt)
	}
}

func (s *Store) indexPathLocked() string {
	if s.indexPath != "" {
		return s.indexPath
	}
	return filepath.Join(s.receiveDir, ".kuaichuan_items.json")
}

func (s *Store) saveItemsLocked() error {
	data, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return err
	}
	p := s.indexPathLocked()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(p, data)
}

func (s *Store) loadItems() {
	s.mu.Lock()
	defer s.mu.Unlock()
	idxPath := s.indexPathLocked()
	raw, err := os.ReadFile(idxPath)
	migratedLegacy := false
	if err != nil && errors.Is(err, os.ErrNotExist) && s.indexPath != "" {
		legacyPath := filepath.Join(s.receiveDir, ".kuaichuan_items.json")
		if rawLegacy, legErr := os.ReadFile(legacyPath); legErr == nil {
			raw = rawLegacy
			err = nil
			migratedLegacy = true
		}
	}
	if err != nil {
		return
	}
	var loaded []Item
	if json.Unmarshal(raw, &loaded) != nil {
		return
	}
	kept := make([]Item, 0, len(loaded))
	for _, it := range loaded {
		if it.Kind == KindText {
			kept = append(kept, it)
			continue
		}
		if it.LocalPath != "" {
			if _, statErr := os.Stat(it.LocalPath); statErr == nil {
				kept = append(kept, it)
			}
		}
	}
	s.items = kept
	if len(s.items) > 0 {
		s.itemsVersion = 1
	}
	if migratedLegacy {
		_ = s.saveItemsLocked()
	}
}

func (au *activeUpload) snapshotLocked() UploadProgress {
	st := au.status
	if st == UploadStatusCompleting {
		st = UploadStatusUploading
	}
	return UploadProgress{
		UploadID:       au.meta.UploadID,
		Filename:       au.meta.Filename,
		TotalBytes:     au.meta.TotalBytes,
		ReceivedBytes:  au.receivedBytes,
		ChunkSize:      au.meta.ChunkSize,
		TotalChunks:    au.meta.TotalChunks,
		ReceivedChunks: au.receivedCount,
		SpeedBps:       au.speedBps,
		Status:         st,
	}
}

func (au *activeUpload) saveMetaLocked() error {
	data, err := json.Marshal(au.meta)
	if err != nil {
		return err
	}
	return writeFileAtomic(au.metaPath, data)
}

func writeFileAtomic(targetPath string, data []byte) error {
	dir := filepath.Dir(targetPath)
	tmpFile, err := os.CreateTemp(dir, filepath.Base(targetPath)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	backoffs := []time.Duration{0, 15 * time.Millisecond, 30 * time.Millisecond, 60 * time.Millisecond}
	var renameErr error
	for _, wait := range backoffs {
		if wait > 0 {
			time.Sleep(wait)
		}
		renameErr = os.Rename(tmpName, targetPath)
		if renameErr == nil {
			cleanup = false
			return nil
		}
	}
	return renameErr
}

func collectDone(done []bool) []int {
	var out []int
	for i, ok := range done {
		if ok {
			out = append(out, i)
		}
	}
	return out
}

func expectedChunkLen(totalBytes int64, chunkSize, totalChunks, index int) int64 {
	if totalChunks == 0 || index < 0 || index >= totalChunks {
		return 0
	}
	if index < totalChunks-1 {
		return int64(chunkSize)
	}
	rem := totalBytes - int64(index)*int64(chunkSize)
	return rem
}

// SanitizeFilename removes directory traversal and invalid Windows filename characters.
func SanitizeFilename(name string) string {
	s := strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	var b strings.Builder
	for _, r := range s {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.Trim(b.String(), ". ")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "unnamed_file"
	}
	stem := cleaned
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	upperBase := strings.ToUpper(strings.TrimRight(stem, " "))
	reserved := []string{
		"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "COM¹", "COM²", "COM³",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "LPT¹", "LPT²", "LPT³",
	}
	if slices.Contains(reserved, upperBase) {
		cleaned = "_" + cleaned
	}
	return cleaned
}

func createUniqueFileExclusive(dir, filename string) (*os.File, string, error) {
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	tryPath := func(p string) (*os.File, error) {
		return os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	}
	first := filepath.Join(dir, filename)
	if f, err := tryPath(first); err == nil {
		return f, first, nil
	} else if !errors.Is(err, os.ErrExist) {
		return nil, "", err
	}
	for i := 1; i < 10000; i++ {
		p := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		if f, err := tryPath(p); err == nil {
			return f, p, nil
		} else if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	last := filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, time.Now().UnixNano(), ext))
	f, err := tryPath(last)
	if err != nil {
		return nil, "", err
	}
	return f, last, nil
}

func measureFolder(dirPath string) (int, int64, error) {
	realDir, err := resolveRealPath(dirPath)
	if err != nil {
		return 0, 0, err
	}
	if fi, err := os.Stat(realDir); err != nil {
		return 0, 0, err
	} else if !fi.IsDir() {
		return 0, 0, errors.New("path is not a directory")
	}

	var count int
	var total int64
	err = filepath.WalkDir(realDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				count++
				total += fi.Size()
			}
		}
		return nil
	})
	return count, total, err
}

func detectFileMime(path string) string {
	if ext := filepath.Ext(path); ext != "" {
		if m := mime.TypeByExtension(strings.ToLower(ext)); m != "" {
			return m
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer f.Close()
	var head [512]byte
	n, _ := f.Read(head[:])
	if n == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(head[:n])
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Store) moveToUniqueDest(src, dir, filename string) (string, error) {
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	tryCandidate := func(dst string) (bool, error) {
		err := moveFileNoReplace(src, dst)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}

	s.destMu.Lock()
	var crossVolErr error
	first := filepath.Join(dir, filename)
	if done, err := tryCandidate(first); done {
		s.destMu.Unlock()
		return first, nil
	} else if err != nil {
		crossVolErr = err
	}
	if crossVolErr == nil {
		for i := 1; i < 10000; i++ {
			cand := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
			if done, err := tryCandidate(cand); done {
				s.destMu.Unlock()
				return cand, nil
			} else if err != nil {
				crossVolErr = err
				break
			}
		}
	}
	if crossVolErr == nil {
		cand := filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, time.Now().UnixNano(), ext))
		if done, err := tryCandidate(cand); done {
			s.destMu.Unlock()
			return cand, nil
		} else if err != nil {
			crossVolErr = err
		}
	}

	// Cross-volume fallback: reserve a unique destination via O_EXCL while holding destMu, then release destMu during copy.
	out, dst, createErr := createUniqueFileExclusive(dir, filename)
	s.destMu.Unlock()
	if createErr != nil {
		if crossVolErr != nil {
			return "", crossVolErr
		}
		return "", createErr
	}

	in, err := os.Open(src)
	if err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return "", err
	}
	_, copyErr := io.Copy(out, in)
	closeIn := in.Close()
	closeOut := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return "", copyErr
	}
	if closeIn != nil {
		_ = os.Remove(dst)
		return "", closeIn
	}
	if closeOut != nil {
		_ = os.Remove(dst)
		return "", closeOut
	}
	_ = os.Remove(src)
	return dst, nil
}

func isSubPath(base, target string) bool {
	absBase, err1 := filepath.Abs(base)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveRealPath resolves both POSIX/Windows symlinks and Windows directory junctions
// (which Go 1.23+ marks as os.ModeIrregular so filepath.EvalSymlinks alone does not follow them).
func resolveRealPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cur, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	for hop := 0; hop < 32; hop++ {
		changed := false
		vol := filepath.VolumeName(cur)
		rest := strings.TrimPrefix(cur, vol)
		prefix := vol
		if strings.HasPrefix(rest, string(filepath.Separator)) {
			prefix += string(filepath.Separator)
			rest = strings.TrimPrefix(rest, string(filepath.Separator))
		}
		if rest == "" {
			return cur, nil
		}
		parts := strings.Split(rest, string(filepath.Separator))
		built := prefix
		for i, part := range parts {
			if part == "" {
				continue
			}
			if built == "" || strings.HasSuffix(built, string(filepath.Separator)) {
				built += part
			} else {
				built += string(filepath.Separator) + part
			}
			fi, lErr := os.Lstat(built)
			if lErr != nil {
				return "", lErr
			}
			if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				target, rErr := os.Readlink(built)
				if rErr == nil && target != "" {
					if !filepath.IsAbs(target) {
						target = filepath.Join(filepath.Dir(built), target)
					}
					tail := ""
					if i+1 < len(parts) {
						tail = filepath.Join(parts[i+1:]...)
					}
					nextPath := target
					if tail != "" {
						nextPath = filepath.Join(target, tail)
					}
					evalNext, eErr := filepath.EvalSymlinks(nextPath)
					if eErr != nil {
						return "", eErr
					}
					cur = evalNext
					changed = true
					break
				}
			}
		}
		if !changed {
			return cur, nil
		}
	}
	return "", errors.New("too many symbolic links or junctions")
}

func isRealSubPath(base, target string) bool {
	if !isSubPath(base, target) {
		return false
	}
	absBase, err1 := filepath.Abs(base)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	realBase, err := resolveRealPath(absBase)
	if err != nil {
		return false
	}
	realTargetDir, err := resolveRealPath(filepath.Dir(absTarget))
	if err != nil {
		return false
	}
	realTarget := filepath.Join(realTargetDir, filepath.Base(absTarget))
	if !isSubPath(realBase, realTarget) {
		return false
	}
	fi, err := os.Lstat(realTarget)
	if err != nil {
		return false
	}
	return fi.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 && !fi.IsDir()
}

func imageExtForMime(mimeType string) string {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch mediaType {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/bmp":
		return ".bmp"
	case "image/svg+xml":
		return ".svg"
	case "image/heic":
		return ".heic"
	case "image/heif":
		return ".heif"
	}
	if exts, err := mime.ExtensionsByType(mediaType); err == nil && len(exts) > 0 {
		if exts[0] == ".jpe" || exts[0] == ".jfif" {
			return ".jpg"
		}
		return exts[0]
	}
	return ".png"
}

func summarizeText(text string) string {
	s := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", " "))
	s = strings.ReplaceAll(s, "\n", " ")
	runes := []rune(s)
	if len(runes) > 36 {
		return string(runes[:36]) + "…"
	}
	return s
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
