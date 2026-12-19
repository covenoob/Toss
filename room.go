package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var roomIDPattern = regexp.MustCompile(`^\d{4}$`)

// FileMeta describes an uploaded file stored on disk for a room.
type FileMeta struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"createdAt"`
}

// Client represents a connected WebSocket browser tab in a room.
type Client struct {
	conn *websocket.Conn
	send chan []byte
	room *Room
}

// Room holds the ephemeral plain text, file list, and active clients for a 4-digit code.
type Room struct {
	ID           string
	Text         string
	Files        []FileMeta
	Clients      map[*Client]bool
	DestroyTimer *time.Timer
	IdleTimer    *time.Timer
	Destroyed    bool
	mu           sync.Mutex
}

// RoomManager manages all active 4-digit rooms.
type RoomManager struct {
	rooms           map[string]*Room
	mu              sync.RWMutex
	dataDir         string
	gracePeriod     time.Duration
	idleTTL         time.Duration
	maxTextBytes    int
	maxRooms        int
	maxFilesPerRoom int
}

// NewRoomManager creates a RoomManager and cleans any stale temporary files from previous runs.
func NewRoomManager(dataDir string, gracePeriod, idleTTL time.Duration, maxTextBytes, maxRooms, maxFilesPerRoom int) *RoomManager {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatalf("failed to create data dir %s: %v", dataDir, err)
	}
	// Clean leftover room directories from any unclean shutdown.
	entries, err := os.ReadDir(dataDir)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				_ = os.RemoveAll(filepath.Join(dataDir, entry.Name()))
			}
		}
	}

	return &RoomManager{
		rooms:           make(map[string]*Room),
		dataDir:         dataDir,
		gracePeriod:     gracePeriod,
		idleTTL:         idleTTL,
		maxTextBytes:    maxTextBytes,
		maxRooms:        maxRooms,
		maxFilesPerRoom: maxFilesPerRoom,
	}
}

// IsValidRoomID checks whether id is exactly 4 ASCII digits.
func IsValidRoomID(id string) bool {
	return roomIDPattern.MatchString(id)
}

// GetOrCreate returns an existing room or creates a new one if under maxRooms limit.
func (rm *RoomManager) GetOrCreate(id string) (*Room, bool) {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	if r, ok := rm.rooms[id]; ok {
		return r, true
	}
	if rm.maxRooms > 0 && len(rm.rooms) >= rm.maxRooms {
		return nil, false
	}

	r := &Room{
		ID:      id,
		Files:   make([]FileMeta, 0),
		Clients: make(map[*Client]bool),
	}
	r.IdleTimer = time.AfterFunc(rm.idleTTL, func() {
		log.Printf("[room %s] idle TTL reached (%v), destroying", id, rm.idleTTL)
		rm.DestroyRoom(id)
	})
	rm.rooms[id] = r
	return r, true
}

// Get returns an existing room if present.
func (rm *RoomManager) Get(id string) (*Room, bool) {
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	r, ok := rm.rooms[id]
	return r, ok
}

// RoomDir returns the on-disk directory for a room's temporary files.
func (rm *RoomManager) RoomDir(id string) string {
	return filepath.Join(rm.dataDir, id)
}

// AddClient registers a WebSocket client in the room and cancels any pending grace-period destruction.
func (rm *RoomManager) AddClient(r *Room, c *Client) {
	r.mu.Lock()
	if r.Destroyed {
		r.mu.Unlock()
		return
	}
	if r.DestroyTimer != nil {
		r.DestroyTimer.Stop()
		r.DestroyTimer = nil
		log.Printf("[room %s] client reconnected within grace period, destruction cancelled", r.ID)
	}
	r.Clients[c] = true
	r.resetIdleTimerLocked(rm.idleTTL)

	initPayload := mustMarshal(map[string]any{
		"type":   "init",
		"text":   r.Text,
		"files":  r.Files,
		"online": len(r.Clients),
	})
	onlinePayload := mustMarshal(map[string]any{
		"type":   "online",
		"online": len(r.Clients),
	})
	otherClients := r.otherClientsLocked(c)
	r.mu.Unlock()

	c.enqueue(initPayload)
	for _, oc := range otherClients {
		oc.enqueue(onlinePayload)
	}
}

// RemoveClient unregisters a client and schedules room destruction if no clients remain.
func (rm *RoomManager) RemoveClient(r *Room, c *Client) {
	r.mu.Lock()
	if !r.Clients[c] {
		r.mu.Unlock()
		return
	}
	delete(r.Clients, c)
	close(c.send)
	remaining := len(r.Clients)

	var onlinePayload []byte
	var otherClients []*Client
	if remaining > 0 {
		onlinePayload = mustMarshal(map[string]any{
			"type":   "online",
			"online": remaining,
		})
		otherClients = r.otherClientsLocked(nil)
	} else if !r.Destroyed {
		if r.DestroyTimer != nil {
			r.DestroyTimer.Stop()
		}
		log.Printf("[room %s] all clients disconnected, destroying in %v", r.ID, rm.gracePeriod)
		r.DestroyTimer = time.AfterFunc(rm.gracePeriod, func() {
			rm.DestroyRoomIfEmpty(r.ID)
		})
	}
	r.mu.Unlock()

	for _, oc := range otherClients {
		oc.enqueue(onlinePayload)
	}
}

// DestroyRoomIfEmpty destroys the room only if it still has zero connected clients.
func (rm *RoomManager) DestroyRoomIfEmpty(id string) {
	rm.mu.Lock()
	r, ok := rm.rooms[id]
	if !ok {
		rm.mu.Unlock()
		return
	}
	r.mu.Lock()
	if len(r.Clients) > 0 || r.Destroyed {
		r.mu.Unlock()
		rm.mu.Unlock()
		return
	}
	r.Destroyed = true
	if r.DestroyTimer != nil {
		r.DestroyTimer.Stop()
		r.DestroyTimer = nil
	}
	if r.IdleTimer != nil {
		r.IdleTimer.Stop()
		r.IdleTimer = nil
	}
	r.Files = nil
	r.Text = ""
	r.mu.Unlock()

	delete(rm.rooms, id)
	rm.mu.Unlock()

	_ = os.RemoveAll(rm.RoomDir(id))
	log.Printf("[room %s] destroyed (grace period elapsed)", id)
}

// DestroyRoom immediately destroys a room, notifies all connected clients, and wipes disk files.
func (rm *RoomManager) DestroyRoom(id string) {
	rm.mu.Lock()
	r, ok := rm.rooms[id]
	if !ok {
		rm.mu.Unlock()
		_ = os.RemoveAll(rm.RoomDir(id))
		return
	}
	delete(rm.rooms, id)
	rm.mu.Unlock()

	r.mu.Lock()
	if r.Destroyed {
		r.mu.Unlock()
		return
	}
	r.Destroyed = true
	if r.DestroyTimer != nil {
		r.DestroyTimer.Stop()
		r.DestroyTimer = nil
	}
	if r.IdleTimer != nil {
		r.IdleTimer.Stop()
		r.IdleTimer = nil
	}
	clients := r.otherClientsLocked(nil)
	r.Clients = make(map[*Client]bool)
	r.Files = nil
	r.Text = ""
	r.mu.Unlock()

	payload := mustMarshal(map[string]any{"type": "destroyed"})
	for _, c := range clients {
		c.enqueue(payload)
		close(c.send)
	}

	_ = os.RemoveAll(rm.RoomDir(id))
	log.Printf("[room %s] immediately destroyed", id)
}

// UpdateText updates the room's plain text and broadcasts it to all other clients.
func (rm *RoomManager) UpdateText(r *Room, sender *Client, text string) {
	if len(text) > rm.maxTextBytes {
		text = text[:rm.maxTextBytes]
	}

	r.mu.Lock()
	if r.Destroyed {
		r.mu.Unlock()
		return
	}
	r.Text = text
	r.resetIdleTimerLocked(rm.idleTTL)
	otherClients := r.otherClientsLocked(sender)
	r.mu.Unlock()

	payload := mustMarshal(map[string]any{
		"type": "text_update",
		"text": text,
	})
	for _, oc := range otherClients {
		oc.enqueue(payload)
	}
}

// AddFile appends a file to the room and broadcasts the updated file list.
func (rm *RoomManager) AddFile(r *Room, meta FileMeta) bool {
	r.mu.Lock()
	if r.Destroyed || (rm.maxFilesPerRoom > 0 && len(r.Files) >= rm.maxFilesPerRoom) {
		r.mu.Unlock()
		_ = os.Remove(filepath.Join(rm.RoomDir(r.ID), meta.ID))
		return false
	}
	r.Files = append(r.Files, meta)
	r.resetIdleTimerLocked(rm.idleTTL)
	filesCopy := make([]FileMeta, len(r.Files))
	copy(filesCopy, r.Files)
	clients := r.otherClientsLocked(nil)
	r.mu.Unlock()

	payload := mustMarshal(map[string]any{
		"type":  "files_update",
		"files": filesCopy,
	})
	for _, c := range clients {
		c.enqueue(payload)
	}
	return true
}

// DeleteFile removes a single file from the room and broadcasts the updated list.
func (rm *RoomManager) DeleteFile(r *Room, fileID string) bool {
	r.mu.Lock()
	if r.Destroyed {
		r.mu.Unlock()
		return false
	}
	idx := -1
	for i, f := range r.Files {
		if f.ID == fileID {
			idx = i
			break
		}
	}
	if idx == -1 {
		r.mu.Unlock()
		return false
	}
	r.Files = append(r.Files[:idx], r.Files[idx+1:]...)
	r.resetIdleTimerLocked(rm.idleTTL)
	filesCopy := make([]FileMeta, len(r.Files))
	copy(filesCopy, r.Files)
	clients := r.otherClientsLocked(nil)
	r.mu.Unlock()

	_ = os.Remove(filepath.Join(rm.RoomDir(r.ID), fileID))

	payload := mustMarshal(map[string]any{
		"type":  "files_update",
		"files": filesCopy,
	})
	for _, c := range clients {
		c.enqueue(payload)
	}
	return true
}

// DeleteFiles removes multiple files from the room in one batch and broadcasts once.
func (rm *RoomManager) DeleteFiles(r *Room, fileIDs []string) int {
	if len(fileIDs) == 0 {
		return 0
	}
	target := make(map[string]bool, len(fileIDs))
	for _, id := range fileIDs {
		target[id] = true
	}

	r.mu.Lock()
	if r.Destroyed {
		r.mu.Unlock()
		return 0
	}
	kept := make([]FileMeta, 0, len(r.Files))
	removed := make([]string, 0)
	for _, f := range r.Files {
		if target[f.ID] {
			removed = append(removed, f.ID)
		} else {
			kept = append(kept, f)
		}
	}
	if len(removed) == 0 {
		r.mu.Unlock()
		return 0
	}
	r.Files = kept
	r.resetIdleTimerLocked(rm.idleTTL)
	filesCopy := make([]FileMeta, len(r.Files))
	copy(filesCopy, r.Files)
	clients := r.otherClientsLocked(nil)
	r.mu.Unlock()

	for _, id := range removed {
		_ = os.Remove(filepath.Join(rm.RoomDir(r.ID), id))
	}

	payload := mustMarshal(map[string]any{
		"type":  "files_update",
		"files": filesCopy,
	})
	for _, c := range clients {
		c.enqueue(payload)
	}
	return len(removed)
}

// GetFiles returns metadata for the requested file IDs (or all files if ids is empty).
func (rm *RoomManager) GetFiles(r *Room, ids []string) []FileMeta {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(ids) == 0 {
		out := make([]FileMeta, len(r.Files))
		copy(out, r.Files)
		return out
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := make([]FileMeta, 0, len(ids))
	for _, f := range r.Files {
		if want[f.ID] {
			out = append(out, f)
		}
	}
	return out
}

// GetFile returns metadata for a file in the room if it exists.
func (rm *RoomManager) GetFile(r *Room, fileID string) (FileMeta, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.Files {
		if f.ID == fileID {
			return f, true
		}
	}
	return FileMeta{}, false
}

func (r *Room) resetIdleTimerLocked(ttl time.Duration) {
	if r.IdleTimer != nil {
		r.IdleTimer.Reset(ttl)
	}
}

func (r *Room) otherClientsLocked(exclude *Client) []*Client {
	list := make([]*Client, 0, len(r.Clients))
	for c := range r.Clients {
		if c != exclude {
			list = append(list, c)
		}
	}
	return list
}

func (c *Client) enqueue(msg []byte) {
	select {
	case c.send <- msg:
	default:
		// Drop if client send buffer is full to avoid blocking the room.
	}
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func randomHexID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
