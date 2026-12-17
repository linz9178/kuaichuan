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

	UploadStatusUploading = "uploading"
	UploadStatusCompleted = "completed"
	UploadStatusCancelled = "cancelled"
	UploadStatusError     = "error"

	defaultChunkBytes = 4 * 1024 * 1024
	maxChunkBytes     = 16 * 1024 * 1024
	maxItemsKept      = 200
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
	LocalPath string     `json:"localPath,omitempty"`
	SHA256    string     `json:"sha256,omitempty"`
	Picked    bool       `json:"picked"`
	PickedAt  *time.Time `json:"pickedAt,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
}

// PublicCopy strips local filesystem path details before exposing to the mobile API.
func (i Item) PublicCopy() Item {
	i.LocalPath = ""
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
}

// Event is emitted whenever items or upload progress change.
type Event struct {
	Type   string          `json:"type"`
	Item   *Item           `json:"item,omitempty"`
	ItemID string          `json:"itemId,omitempty"`
	Upload *UploadProgress `json:"upload,omitempty"`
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
	meta          uploadMeta
	done          []bool
	receivedCount int
	receivedBytes int64
	partFile      *os.File
	partPath      string
	metaPath      string
	lastUpdate    time.Time
	speedBps      float64
	status        string
}

// Store manages transfer items, persistent history, and concurrent resumable uploads.
type Store struct {
	mu         sync.RWMutex
	destMu     sync.Mutex
	receiveDir string
	items      []Item
	uploads    map[string]*activeUpload
	onEvent    func(Event)
}

// NewStore creates a Store rooted at receiveDir and loads persisted transfer history.
func NewStore(receiveDir string, onEvent func(Event)) (*Store, error) {
	if err := config.EnsureReceiveDir(receiveDir); err != nil {
		return nil, err
	}
	s := &Store{
		receiveDir: receiveDir,
		uploads:    make(map[string]*activeUpload),
		onEvent:    onEvent,
	}
	s.loadItems()
	cleanStaleTempFiles(receiveDir, 7*24*time.Hour)
	return s, nil
}

// Close closes any open temporary upload file handles cleanly.
func (s *Store) Close() {
	s.mu.RLock()
	ups := make([]*activeUpload, 0, len(s.uploads))
	for _, u := range s.uploads {
		ups = append(ups, u)
	}
	s.mu.RUnlock()

	for _, u := range ups {
		u.mu.Lock()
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
	s.saveItemsLocked()
	s.mu.Unlock()
	cleanStaleTempFiles(dir, 7*24*time.Hour)
	return nil
}

// Items returns a copy of all items ordered newest-first.
func (s *Store) Items() []Item {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Item, len(s.items))
	copy(out, s.items)
	return out
}

// PublicItems returns items with local disk paths redacted for the phone API.
func (s *Store) PublicItems() []Item {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Item, len(s.items))
	for i, it := range s.items {
		out[i] = it.PublicCopy()
	}
	return out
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
	dest := uniqueDestPath(clipsDir, safe)
	writeErr := os.WriteFile(dest, data, 0o644)
	s.destMu.Unlock()
	if writeErr != nil {
		return Item{}, writeErr
	}
	sum := sha256.Sum256(data)
	it := Item{
		ID:        newID(),
		Kind:      KindImage,
		Direction: direction,
		Name:      filepath.Base(dest),
		Size:      int64(len(data)),
		MimeType:  mimeType,
		LocalPath: dest,
		SHA256:    hex.EncodeToString(sum[:]),
		CreatedAt: time.Now(),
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
	s.saveItemsLocked()
	s.mu.Unlock()

	if deleteFromDisk && target.LocalPath != "" && isSubPath(recvDir, target.LocalPath) {
		_ = os.Remove(target.LocalPath)
	}
	s.emit(Event{Type: "item_deleted", ItemID: id})
	return true
}

// ClearItems removes all history entries (never deletes user files on disk).
func (s *Store) ClearItems() {
	s.mu.Lock()
	s.items = nil
	s.saveItemsLocked()
	s.mu.Unlock()
	s.emit(Event{Type: "items_cleared"})
}

// MarkPicked marks a single item as picked up by the receiving device and emits item_updated.
func (s *Store) MarkPicked(id string) (Item, bool) {
	s.mu.Lock()
	var updated Item
	found := false
	for i := range s.items {
		if s.items[i].ID == id {
			now := time.Now()
			if !s.items[i].Picked {
				s.items[i].Picked = true
				s.items[i].PickedAt = &now
				s.saveItemsLocked()
			}
			updated = s.items[i]
			found = true
			break
		}
	}
	s.mu.Unlock()
	if found {
		s.emit(Event{Type: "item_updated", Item: &updated})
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
		s.saveItemsLocked()
	}
	s.mu.Unlock()

	for i := range updatedList {
		it := updatedList[i]
		s.emit(Event{Type: "item_updated", Item: &it})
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
		totalChunks = int((req.Size + int64(chunkSize) - 1) / int64(chunkSize))
	}

	rawKey := fmt.Sprintf("%s|%s|%d|%d|%d", strings.TrimSpace(req.ClientID), safeName, req.Size, req.LastModified, chunkSize)
	sum := sha256.Sum256([]byte(rawKey))
	uploadID := hex.EncodeToString(sum[:])[:24]

	s.mu.Lock()
	recvDir := s.receiveDir
	existing := s.uploads[uploadID]
	s.mu.Unlock()

	if existing != nil {
		existing.mu.Lock()
		uploaded := collectDone(existing.done)
		resp := InitUploadResponse{
			UploadID:       uploadID,
			Filename:       existing.meta.Filename,
			ChunkSize:      existing.meta.ChunkSize,
			TotalChunks:    existing.meta.TotalChunks,
			UploadedChunks: uploaded,
		}
		existing.mu.Unlock()
		return resp, nil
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

	// Resume from persisted metadata if .part and .json match.
	if rawMeta, err := os.ReadFile(metaPath); err == nil {
		var saved uploadMeta
		if json.Unmarshal(rawMeta, &saved) == nil &&
			saved.TotalBytes == req.Size &&
			saved.ChunkSize == chunkSize &&
			saved.TotalChunks == totalChunks {
			if st, statErr := os.Stat(partPath); statErr == nil && st.Size() <= req.Size {
				for _, idx := range saved.DoneChunks {
					if idx >= 0 && idx < totalChunks && !done[idx] {
						done[idx] = true
						receivedCount++
						receivedBytes += expectedChunkLen(req.Size, chunkSize, totalChunks, idx)
					}
				}
				meta.DoneChunks = saved.DoneChunks
			}
		}
	}

	partFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return InitUploadResponse{}, err
	}

	au := &activeUpload{
		meta:          meta,
		done:          done,
		receivedCount: receivedCount,
		receivedBytes: receivedBytes,
		partFile:      partFile,
		partPath:      partPath,
		metaPath:      metaPath,
		lastUpdate:    time.Now(),
		status:        UploadStatusUploading,
	}
	if err := au.saveMetaLocked(); err != nil {
		_ = partFile.Close()
		return InitUploadResponse{}, err
	}

	s.mu.Lock()
	if raced := s.uploads[uploadID]; raced != nil {
		s.mu.Unlock()
		_ = partFile.Close()
		raced.mu.Lock()
		resp := InitUploadResponse{
			UploadID:       uploadID,
			Filename:       raced.meta.Filename,
			ChunkSize:      raced.meta.ChunkSize,
			TotalChunks:    raced.meta.TotalChunks,
			UploadedChunks: collectDone(raced.done),
		}
		raced.mu.Unlock()
		return resp, nil
	}
	s.uploads[uploadID] = au
	s.mu.Unlock()

	prog := au.snapshotLocked()
	s.emit(Event{Type: "upload_progress", Upload: &prog})

	return InitUploadResponse{
		UploadID:       uploadID,
		Filename:       safeName,
		ChunkSize:      chunkSize,
		TotalChunks:    totalChunks,
		UploadedChunks: collectDone(done),
	}, nil
}

// WriteChunk writes one chunk at its exact offset; safe for concurrent out-of-order calls.
func (s *Store) WriteChunk(uploadID string, index int, data []byte) (UploadProgress, error) {
	s.mu.RLock()
	au := s.uploads[uploadID]
	s.mu.RUnlock()
	if au == nil {
		return UploadProgress{}, errors.New("upload session not found")
	}

	au.mu.Lock()
	if au.status != UploadStatusUploading || au.partFile == nil {
		au.mu.Unlock()
		return UploadProgress{}, errors.New("upload session is not active")
	}
	if index < 0 || index >= au.meta.TotalChunks {
		au.mu.Unlock()
		return UploadProgress{}, fmt.Errorf("chunk index %d out of range [0, %d)", index, au.meta.TotalChunks)
	}
	expected := expectedChunkLen(au.meta.TotalBytes, au.meta.ChunkSize, au.meta.TotalChunks, index)
	if int64(len(data)) != expected {
		au.mu.Unlock()
		return UploadProgress{}, fmt.Errorf("chunk %d length mismatch: got %d want %d", index, len(data), expected)
	}
	offset := int64(index) * int64(au.meta.ChunkSize)
	pf := au.partFile
	au.mu.Unlock()

	// WriteAt is thread-safe on distinct file offsets on Windows and POSIX.
	if _, err := pf.WriteAt(data, offset); err != nil {
		return UploadProgress{}, err
	}

	au.mu.Lock()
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
	_ = au.saveMetaLocked()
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
	if au.partFile != nil {
		if err := au.partFile.Truncate(au.meta.TotalBytes); err != nil {
			au.mu.Unlock()
			return Item{}, err
		}
		if err := au.partFile.Sync(); err != nil {
			au.mu.Unlock()
			return Item{}, err
		}
		if err := au.partFile.Close(); err != nil {
			au.mu.Unlock()
			return Item{}, err
		}
		au.partFile = nil
	}

	failComplete := func(err error) (Item, error) {
		au.status = UploadStatusError
		au.mu.Unlock()
		s.mu.Lock()
		if s.uploads[uploadID] == au {
			delete(s.uploads, uploadID)
		}
		s.mu.Unlock()
		return Item{}, err
	}

	hashHex, err := hashFileSHA256(au.partPath)
	if err != nil {
		return failComplete(err)
	}

	s.destMu.Lock()
	dest := uniqueDestPath(recvDir, au.meta.Filename)
	moveErr := moveFile(au.partPath, dest)
	s.destMu.Unlock()
	if moveErr != nil {
		return failComplete(moveErr)
	}
	_ = os.Remove(au.metaPath)

	mimeType := au.meta.MimeType
	if mimeType == "" {
		mimeType = detectFileMime(dest)
	}
	kind := KindFile
	if strings.HasPrefix(mimeType, "image/") {
		kind = KindImage
	}

	au.status = UploadStatusCompleted
	prog := au.snapshotLocked()
	totalBytes := au.meta.TotalBytes
	au.mu.Unlock()

	s.mu.Lock()
	delete(s.uploads, uploadID)
	s.mu.Unlock()

	it := Item{
		ID:        newID(),
		Kind:      kind,
		Direction: DirPhoneToPC,
		Name:      filepath.Base(dest),
		Size:      totalBytes,
		MimeType:  mimeType,
		LocalPath: dest,
		SHA256:    hashHex,
		CreatedAt: time.Now(),
	}
	s.emit(Event{Type: "upload_progress", Upload: &prog})
	s.prependItem(it)
	return it, nil
}

// CancelUpload aborts an in-progress upload and removes temporary files.
func (s *Store) CancelUpload(uploadID string) error {
	s.mu.Lock()
	au := s.uploads[uploadID]
	delete(s.uploads, uploadID)
	s.mu.Unlock()

	if au == nil {
		return nil
	}

	au.mu.Lock()
	au.status = UploadStatusCancelled
	if au.partFile != nil {
		_ = au.partFile.Close()
		au.partFile = nil
	}
	_ = os.Remove(au.partPath)
	_ = os.Remove(au.metaPath)
	prog := au.snapshotLocked()
	au.mu.Unlock()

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
		s.items = s.items[:maxItemsKept]
	}
	s.saveItemsLocked()
	s.mu.Unlock()

	for _, oldID := range removedIDs {
		s.emit(Event{Type: "item_deleted", ItemID: oldID})
	}
	s.emit(Event{Type: "item_added", Item: &it})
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
	s.mu.Lock()
	s.items = append([]Item{it}, s.items...)
	if len(s.items) > maxItemsKept {
		s.items = s.items[:maxItemsKept]
	}
	s.saveItemsLocked()
	s.mu.Unlock()
	s.emit(Event{Type: "item_added", Item: &it})
}

func (s *Store) emit(evt Event) {
	if s.onEvent != nil {
		s.onEvent(evt)
	}
}

func (s *Store) indexPathLocked() string {
	return filepath.Join(s.receiveDir, ".kuaichuan_items.json")
}

func (s *Store) saveItemsLocked() {
	data, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return
	}
	p := s.indexPathLocked()
	tmp := p + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, p)
	}
}

func (s *Store) loadItems() {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.indexPathLocked())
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
}

func (au *activeUpload) snapshotLocked() UploadProgress {
	return UploadProgress{
		UploadID:       au.meta.UploadID,
		Filename:       au.meta.Filename,
		TotalBytes:     au.meta.TotalBytes,
		ReceivedBytes:  au.receivedBytes,
		ChunkSize:      au.meta.ChunkSize,
		TotalChunks:    au.meta.TotalChunks,
		ReceivedChunks: au.receivedCount,
		SpeedBps:       au.speedBps,
		Status:         au.status,
	}
}

func (au *activeUpload) saveMetaLocked() error {
	data, err := json.Marshal(au.meta)
	if err != nil {
		return err
	}
	tmp := au.metaPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, au.metaPath)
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
	upperBase := strings.ToUpper(strings.TrimSuffix(cleaned, filepath.Ext(cleaned)))
	reserved := []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"}
	if slices.Contains(reserved, upperBase) {
		cleaned = "_" + cleaned
	}
	return cleaned
}

func uniqueDestPath(dir, filename string) string {
	candidate := filepath.Join(dir, filename)
	if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate
	}
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	for i := 1; i < 10000; i++ {
		next := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		if _, err := os.Stat(next); errors.Is(err, os.ErrNotExist) {
			return next
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, time.Now().UnixNano(), ext))
}

func measureFolder(dirPath string) (int, int64, error) {
	var count int
	var total int64
	err := filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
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

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = in.Close()
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeIn := in.Close()
	closeOut := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeIn != nil {
		return closeIn
	}
	if closeOut != nil {
		return closeOut
	}
	return os.Remove(src)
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
