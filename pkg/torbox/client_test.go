package torbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/robofuse/robofuse/internal/config"
)

func TestGetLibraryConvertsReadyTorrents(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/api/torrents/mylist" {
			t.Fatalf("path = %q, want /api/torrents/mylist", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"success": true,
			"error": null,
			"detail": "ok",
			"data": [
				{
					"id": 42,
					"hash": "ABCDEF123456",
					"name": "Example Movie 2026",
					"size": 12345,
					"download_state": "cached",
					"progress": 100,
					"download_present": true,
					"download_finished": true,
					"cached": true,
					"files": [
						{"id": 7, "name": "Example.Movie.2026.mkv", "size": 12345, "mimetype": "video/x-matroska"},
						{"id": 9, "name": "Example.Movie.2026.srt", "size": 234, "mimetype": "application/x-subrip"},
						{"id": 10, "name": "cover.jpg", "size": 345, "mimetype": "image/jpeg"}
					]
				},
				{
					"id": 43,
					"hash": "NOTREADY",
					"name": "Not Ready",
					"download_state": "downloading",
					"download_present": false,
					"files": [
						{"id": 8, "name": "Not.Ready.mkv", "size": 12345}
					]
				}
			]
		}`))
	}))
	defer server.Close()

	client := New(&config.Config{TorboxAPIKey: "tb-key"})
	client.Host = server.URL

	snapshot, err := client.GetLibrary(context.Background())
	if err != nil {
		t.Fatalf("GetLibrary() error = %v", err)
	}
	if gotAuth != "Bearer tb-key" {
		t.Fatalf("Authorization = %q, want Bearer token", gotAuth)
	}
	if len(snapshot.Torrents) != 1 {
		t.Fatalf("torrents = %d, want 1", len(snapshot.Torrents))
	}
	torrent := snapshot.Torrents[0]
	if torrent.ID != "torbox-42" {
		t.Fatalf("torrent ID = %q, want torbox-42", torrent.ID)
	}
	if torrent.Hash != "torbox-abcdef123456" {
		t.Fatalf("torrent hash = %q, want provider-prefixed hash", torrent.Hash)
	}
	if len(torrent.Links) != 1 {
		t.Fatalf("links = %d, want 1 video-only link", len(torrent.Links))
	}

	download := snapshot.Downloads[torrent.Links[0]]
	if download == nil {
		t.Fatalf("download not found for link %q", torrent.Links[0])
	}
	if download.Filename != "Example.Movie.2026.mkv" {
		t.Fatalf("filename = %q", download.Filename)
	}
	if !strings.Contains(download.Download, "/api/torrents/requestdl?") ||
		!strings.Contains(download.Download, "torrent_id=42") ||
		!strings.Contains(download.Download, "file_id=7") ||
		!strings.Contains(download.Download, "redirect=true") {
		t.Fatalf("download URL = %q, want TorBox requestdl permalink", download.Download)
	}
}
