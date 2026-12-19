package main

import (
	"archive/zip"
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestIsValidRoomID(t *testing.T) {
	valid := []string{"0000", "1234", "9999"}
	for _, id := range valid {
		if !IsValidRoomID(id) {
			t.Fatalf("expected %q to be valid", id)
		}
	}
	invalid := []string{"", "123", "12345", "abcd", "12a4"}
	for _, id := range invalid {
		if IsValidRoomID(id) {
			t.Fatalf("expected %q to be invalid", id)
		}
	}
}

func TestRoomGracePeriodAndDestruction(t *testing.T) {
	tmpDir := t.TempDir()
	rm := NewRoomManager(tmpDir, 150*time.Millisecond, time.Minute, 1024*1024, 100, 50)
	cfg := Config{
		Port:            "0",
		DataDir:         tmpDir,
		GracePeriod:     150 * time.Millisecond,
		IdleTTL:         time.Minute,
		MaxTextBytes:    1024 * 1024,
		MaxRooms:        100,
		MaxFilesPerRoom: 50,
	}
	srv, err := NewServer(rm, cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/4321"

	// Connect WS client 1
	c1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	// Read initial message
	if _, _, err := c1.ReadMessage(); err != nil {
		t.Fatalf("read init: %v", err)
	}

	// Send text update
	if err := c1.WriteJSON(map[string]string{"type": "text_update", "text": "hello lan"}); err != nil {
		t.Fatalf("write text_update: %v", err)
	}

	// Upload a file via multipart POST
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("files", "hello.txt")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	_, _ = fw.Write([]byte("file-content-123"))
	_ = mw.Close()

	resp, err := http.Post(ts.URL+"/api/room/4321/files", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on upload, got %d", resp.StatusCode)
	}

	// Close c1 and reconnect within grace period (50ms < 150ms)
	_ = c1.Close()
	time.Sleep(50 * time.Millisecond)

	c2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	_, initMsg, err := c2.ReadMessage()
	if err != nil {
		t.Fatalf("read c2 init: %v", err)
	}
	if !strings.Contains(string(initMsg), "hello lan") || !strings.Contains(string(initMsg), "hello.txt") {
		t.Fatalf("expected preserved text and file after reconnect, got: %s", string(initMsg))
	}

	// Verify file download works
	room, ok := rm.Get("4321")
	if !ok || len(room.Files) != 1 {
		t.Fatalf("expected 1 file in room")
	}
	dlResp, err := http.Get(ts.URL + "/api/room/4321/files/" + room.Files[0].ID)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	dlBytes, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if string(dlBytes) != "file-content-123" {
		t.Fatalf("unexpected downloaded content: %q", string(dlBytes))
	}

	// Test batch ZIP download
	zipResp, err := http.Get(ts.URL + "/api/room/4321/files/archive?ids=" + room.Files[0].ID)
	if err != nil {
		t.Fatalf("archive download: %v", err)
	}
	zipBytes, _ := io.ReadAll(zipResp.Body)
	_ = zipResp.Body.Close()
	if zipResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on archive, got %d", zipResp.StatusCode)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "hello.txt" {
		t.Fatalf("unexpected zip archive contents: err=%v files=%d", err, len(zr.File))
	}

	// Test batch delete
	delBody := strings.NewReader(`{"ids":["` + room.Files[0].ID + `"]}`)
	delResp, err := http.Post(ts.URL+"/api/room/4321/files/batch-delete", "application/json", delBody)
	if err != nil {
		t.Fatalf("batch delete: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on batch delete, got %d", delResp.StatusCode)
	}
	if len(rm.GetFiles(room, nil)) != 0 {
		t.Fatalf("expected 0 files after batch delete")
	}

	// Close c2 and wait past grace period -> room and disk files must be destroyed
	_ = c2.Close()
	time.Sleep(300 * time.Millisecond)

	if _, exists := rm.Get("4321"); exists {
		t.Fatalf("expected room 4321 to be destroyed after grace period")
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "4321")); !os.IsNotExist(err) {
		t.Fatalf("expected room directory to be removed, stat err: %v", err)
	}
}
