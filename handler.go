package main

import (
	"archive/zip"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	qrcode "github.com/skip2/go-qrcode"
)

//go:embed web/index.html
var webFS embed.FS

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     isSameOrigin,
}

func isSameOrigin(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if (r.Method == http.MethodPost || r.Method == http.MethodDelete) && !isSameOrigin(r) {
			http.Error(w, "cross-origin request blocked", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type Server struct {
	rm       *RoomManager
	cfg      Config
	indexBuf []byte
}

func NewServer(rm *RoomManager, cfg Config) (*Server, error) {
	b, err := webFS.ReadFile("web/index.html")
	if err != nil {
		return nil, fmt.Errorf("read embedded index.html: %w", err)
	}
	return &Server{
		rm:       rm,
		cfg:      cfg,
		indexBuf: b,
	}, nil
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", s.handleInfo)
	mux.HandleFunc("GET /api/qr", s.handleQR)
	mux.HandleFunc("GET /ws/{roomID}", s.handleWS)
	mux.HandleFunc("POST /api/room/{roomID}/files", s.handleUpload)
	mux.HandleFunc("GET /api/room/{roomID}/files/archive", s.handleDownloadArchive)
	mux.HandleFunc("POST /api/room/{roomID}/files/batch-delete", s.handleBatchDelete)
	mux.HandleFunc("GET /api/room/{roomID}/files/{fileID}", s.handleDownload)
	mux.HandleFunc("DELETE /api/room/{roomID}/files/{fileID}", s.handleDeleteFile)
	mux.HandleFunc("POST /api/room/{roomID}/destroy", s.handleDestroyRoom)
	mux.HandleFunc("GET /", s.handleIndex)
	return withSecurityHeaders(mux)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path != "" && !IsValidRoomID(path) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data:; connect-src 'self' ws: wss:; frame-ancestors 'none'")
	_, _ = w.Write(s.indexBuf)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"lanIPs":       getLocalIPv4s(),
		"mdnsHost":     s.cfg.MDNSHost(),
		"port":         s.cfg.Port,
		"graceSeconds": int(s.cfg.GracePeriod.Seconds()),
	})
}

func (s *Server) handleQR(w http.ResponseWriter, r *http.Request) {
	text := r.URL.Query().Get("text")
	if text == "" || len(text) > 512 || (!strings.HasPrefix(text, "http://") && !strings.HasPrefix(text, "https://")) {
		http.Error(w, "invalid text", http.StatusBadRequest)
		return
	}
	png, err := qrcode.Encode(text, qrcode.Medium, 256)
	if err != nil {
		http.Error(w, "qr encode failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(png)
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("roomID")
	if !IsValidRoomID(roomID) {
		http.Error(w, "invalid room id", http.StatusBadRequest)
		return
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	room, ok := s.rm.GetOrCreate(roomID)
	if !ok {
		_ = conn.Close()
		return
	}
	client := &Client{
		conn: conn,
		send: make(chan []byte, 32),
		room: room,
	}
	s.rm.AddClient(room, client)

	go s.writePump(client)
	s.readPump(client)
}

type wsIncoming struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (s *Server) readPump(c *Client) {
	defer func() {
		s.rm.RemoveClient(c.room, c)
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(int64(s.cfg.MaxTextBytes) + 4096)
	_ = c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	})

	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			break
		}
		var msg wsIncoming
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "text_update":
			s.rm.UpdateText(c.room, c, msg.Text)
		case "destroy":
			s.rm.DestroyRoom(c.room.ID)
			return
		}
	}
}

func (s *Server) writePump(c *Client) {
	ticker := time.NewTicker(25 * time.Second)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("roomID")
	if !IsValidRoomID(roomID) {
		http.Error(w, "invalid room id", http.StatusBadRequest)
		return
	}

	room, ok := s.rm.Get(roomID)
	if !ok {
		http.Error(w, "room not active", http.StatusNotFound)
		return
	}

	if s.cfg.MaxFileBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxFileBytes)
	}

	// Stream multipart parts directly to DATA_DIR without buffering in RAM or /tmp.
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "invalid multipart request", http.StatusBadRequest)
		return
	}

	roomDir := s.rm.RoomDir(roomID)
	if err := os.MkdirAll(roomDir, 0o755); err != nil {
		http.Error(w, "failed to prepare storage", http.StatusInternalServerError)
		return
	}

	uploaded := make([]FileMeta, 0)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "upload interrupted", http.StatusBadRequest)
			return
		}
		if part.FileName() == "" {
			_ = part.Close()
			continue
		}

		safeName := sanitizeFilename(part.FileName())
		fileID := randomHexID()
		dstPath := filepath.Join(roomDir, fileID)

		dst, err := os.Create(dstPath)
		if err != nil {
			_ = part.Close()
			http.Error(w, "failed to store file", http.StatusInternalServerError)
			return
		}

		written, copyErr := io.Copy(dst, part)
		closeErr := dst.Close()
		_ = part.Close()

		if copyErr != nil || closeErr != nil {
			_ = os.Remove(dstPath)
			var maxErr *http.MaxBytesError
			if errors.As(copyErr, &maxErr) {
				http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "failed to save file", http.StatusInternalServerError)
			return
		}

		meta := FileMeta{
			ID:        fileID,
			Name:      safeName,
			Size:      written,
			CreatedAt: time.Now().UnixMilli(),
		}
		if !s.rm.AddFile(room, meta) {
			http.Error(w, "room file limit reached", http.StatusTooManyRequests)
			return
		}
		uploaded = append(uploaded, meta)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"files": uploaded})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("roomID")
	fileID := r.PathValue("fileID")
	if !IsValidRoomID(roomID) || fileID == "" || strings.ContainsAny(fileID, "/\\.") {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	room, ok := s.rm.Get(roomID)
	if !ok {
		http.NotFound(w, r)
		return
	}

	meta, found := s.rm.GetFile(room, fileID)
	if !found {
		http.NotFound(w, r)
		return
	}

	filePath := filepath.Join(s.rm.RoomDir(roomID), fileID)
	if _, err := os.Stat(filePath); err != nil {
		http.NotFound(w, r)
		return
	}

	encodedName := url.PathEscape(meta.Name)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, meta.Name, encodedName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, filePath)
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("roomID")
	fileID := r.PathValue("fileID")
	if !IsValidRoomID(roomID) {
		http.Error(w, "invalid room id", http.StatusBadRequest)
		return
	}

	room, ok := s.rm.Get(roomID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.rm.DeleteFile(room, fileID) {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("roomID")
	if !IsValidRoomID(roomID) {
		http.Error(w, "invalid room id", http.StatusBadRequest)
		return
	}
	room, ok := s.rm.Get(roomID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	s.rm.DeleteFiles(room, body.IDs)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDownloadArchive(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("roomID")
	if !IsValidRoomID(roomID) {
		http.Error(w, "invalid room id", http.StatusBadRequest)
		return
	}
	room, ok := s.rm.Get(roomID)
	if !ok {
		http.NotFound(w, r)
		return
	}

	var ids []string
	if raw := strings.TrimSpace(r.URL.Query().Get("ids")); raw != "" {
		for _, id := range strings.Split(raw, ",") {
			id = strings.TrimSpace(id)
			if id != "" && !strings.ContainsAny(id, "/\\.") {
				ids = append(ids, id)
			}
		}
	}

	files := s.rm.GetFiles(room, ids)
	if len(files) == 0 {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="toss-%s.zip"`, roomID))

	zw := zip.NewWriter(w)
	defer func() { _ = zw.Close() }()

	usedNames := make(map[string]int, len(files))
	for _, meta := range files {
		filePath := filepath.Join(s.rm.RoomDir(roomID), meta.ID)
		f, err := os.Open(filePath)
		if err != nil {
			continue
		}

		entryName := uniqueZipName(meta.Name, usedNames)
		hdr := &zip.FileHeader{
			Name:     entryName,
			Method:   zip.Store, // Zero CPU overhead for LAN speed & OpenWrt
			Modified: time.UnixMilli(meta.CreatedAt),
		}
		ew, err := zw.CreateHeader(hdr)
		if err == nil {
			_, _ = io.Copy(ew, f)
		}
		_ = f.Close()
	}
}

func uniqueZipName(name string, used map[string]int) string {
	count := used[name]
	used[name] = count + 1
	if count == 0 {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	return fmt.Sprintf("%s_%d%s", base, count+1, ext)
}

func (s *Server) handleDestroyRoom(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("roomID")
	if !IsValidRoomID(roomID) {
		http.Error(w, "invalid room id", http.StatusBadRequest)
		return
	}
	s.rm.DestroyRoom(roomID)
	w.WriteHeader(http.StatusNoContent)
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '"' || r == ';' || r == '\'' {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}

func init() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
}
