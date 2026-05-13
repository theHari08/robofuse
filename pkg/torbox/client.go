package torbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/robofuse/robofuse/internal/config"
	"github.com/robofuse/robofuse/internal/logger"
	"github.com/robofuse/robofuse/internal/request"
	"github.com/robofuse/robofuse/pkg/realdebrid"
	"github.com/rs/zerolog"
)

// Client talks to TorBox's torrent API and adapts ready files into robofuse's
// existing torrent/download model.
type Client struct {
	Host   string
	APIKey string

	client *request.Client
	logger zerolog.Logger
}

// New creates a TorBox client.
func New(cfg *config.Config) *Client {
	log := logger.New("torbox")
	headers := map[string]string{
		"Authorization": fmt.Sprintf("Bearer %s", cfg.TorboxAPIKey),
	}

	return &Client{
		Host:   "https://api.torbox.app/v1",
		APIKey: cfg.TorboxAPIKey,
		client: request.New(
			request.WithHeaders(headers),
			request.WithLogger(log),
			request.WithMaxRetries(2),
			request.WithRetryableStatus(429, 500, 502, 503, 504),
			request.WithTimeout(30*time.Second),
		),
		logger: log,
	}
}

// LibrarySnapshot contains TorBox torrents plus their already-addressable
// download entries.
type LibrarySnapshot struct {
	Torrents  []*realdebrid.Torrent
	Downloads map[string]*realdebrid.Download
}

type apiResponse struct {
	Success bool            `json:"success"`
	Error   any             `json:"error"`
	Detail  string          `json:"detail"`
	Data    json.RawMessage `json:"data"`
}

type torrentItem struct {
	ID               int64       `json:"id"`
	Hash             string      `json:"hash"`
	Name             string      `json:"name"`
	Magnet           string      `json:"magnet"`
	Size             int64       `json:"size"`
	CreatedAt        string      `json:"created_at"`
	UpdatedAt        string      `json:"updated_at"`
	DownloadState    string      `json:"download_state"`
	Progress         float64     `json:"progress"`
	ExpiresAt        string      `json:"expires_at"`
	DownloadPresent  bool        `json:"download_present"`
	DownloadFinished bool        `json:"download_finished"`
	Cached           bool        `json:"cached"`
	Files            []fileEntry `json:"files"`
}

type fileEntry struct {
	ID           int64  `json:"id"`
	Hash         string `json:"hash"`
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	Zipped       bool   `json:"zipped"`
	Infected     bool   `json:"infected"`
	MimeType     string `json:"mimetype"`
	ShortName    string `json:"short_name"`
	AbsolutePath string `json:"absolute_path"`
}

// GetLibrary returns ready TorBox torrent files as robofuse-compatible torrents
// and downloads. The STRM URL is a TorBox requestdl permalink with redirect=true,
// as recommended by TorBox for stable automation links.
func (c *Client) GetLibrary(ctx context.Context) (*LibrarySnapshot, error) {
	items, err := c.getTorrentList(ctx)
	if err != nil {
		return nil, err
	}

	snapshot := &LibrarySnapshot{
		Torrents:  make([]*realdebrid.Torrent, 0, len(items)),
		Downloads: make(map[string]*realdebrid.Download),
	}

	for _, item := range items {
		if !item.ready() {
			continue
		}

		torrentID := fmt.Sprintf("torbox-%d", item.ID)
		hash := sanitizeStablePart(item.Hash)
		if hash == "" {
			hash = torrentID
		} else {
			hash = "torbox-" + hash
		}

		torrent := &realdebrid.Torrent{
			ID:       torrentID,
			Filename: item.displayName(),
			Hash:     hash,
			Bytes:    item.Size,
			Status:   "downloaded",
			Progress: item.Progress,
			Links:    make([]string, 0, len(item.Files)),
		}

		for _, file := range item.Files {
			if file.Infected {
				continue
			}
			filename := file.displayName()
			if filename == "" {
				continue
			}
			if !isVideo(filename) {
				continue
			}

			link := fmt.Sprintf("torbox://torrent/%d/file/%d", item.ID, file.ID)
			torrent.Links = append(torrent.Links, link)
			snapshot.Downloads[link] = &realdebrid.Download{
				ID:         "",
				Filename:   filename,
				MimeType:   file.MimeType,
				Filesize:   file.Size,
				Link:       link,
				Host:       "torbox",
				Download:   c.requestDLPermalink(item.ID, file.ID),
				Streamable: 1,
				Generated:  time.Now(),
			}
		}

		if len(torrent.Links) == 0 {
			continue
		}
		snapshot.Torrents = append(snapshot.Torrents, torrent)
	}

	c.logger.Info().
		Int("torrents", len(snapshot.Torrents)).
		Int("downloads", len(snapshot.Downloads)).
		Msg("TorBox library fetched")

	return snapshot, nil
}

func (c *Client) getTorrentList(ctx context.Context) ([]torrentItem, error) {
	var all []torrentItem
	offset := 0
	limit := 1000

	for {
		u := fmt.Sprintf("%s/api/torrents/mylist?offset=%d&limit=%d", c.Host, offset, limit)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, fmt.Errorf("creating TorBox mylist request: %w", err)
		}

		resp, err := c.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetching TorBox torrent list: %w", err)
		}

		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("reading TorBox torrent list: %w", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("TorBox mylist API error: status %d, body: %s", resp.StatusCode, string(body))
		}

		var envelope apiResponse
		if err := json.Unmarshal(body, &envelope); err != nil {
			return nil, fmt.Errorf("parsing TorBox mylist envelope: %w", err)
		}
		if !envelope.Success {
			return nil, fmt.Errorf("TorBox mylist failed: %s", envelope.Detail)
		}

		var batch []torrentItem
		if err := json.Unmarshal(envelope.Data, &batch); err != nil {
			var single torrentItem
			if singleErr := json.Unmarshal(envelope.Data, &single); singleErr != nil {
				return nil, fmt.Errorf("parsing TorBox torrent data: %w", err)
			}
			batch = []torrentItem{single}
		}

		all = append(all, batch...)
		if len(batch) < limit {
			break
		}
		offset += len(batch)
	}

	return all, nil
}

func (c *Client) requestDLPermalink(torrentID, fileID int64) string {
	values := url.Values{}
	values.Set("token", c.APIKey)
	values.Set("torrent_id", strconv.FormatInt(torrentID, 10))
	values.Set("file_id", strconv.FormatInt(fileID, 10))
	values.Set("redirect", "true")
	values.Set("append_name", "true")
	return fmt.Sprintf("%s/api/torrents/requestdl?%s", c.Host, values.Encode())
}

func (t torrentItem) ready() bool {
	state := strings.ToLower(strings.TrimSpace(t.DownloadState))
	return t.DownloadPresent && (t.DownloadFinished || t.Cached || state == "cached" || state == "completed" || state == "uploading")
}

func (t torrentItem) displayName() string {
	if strings.TrimSpace(t.Name) != "" {
		return strings.TrimSpace(t.Name)
	}
	if strings.TrimSpace(t.Hash) != "" {
		return strings.TrimSpace(t.Hash)
	}
	return fmt.Sprintf("TorBox %d", t.ID)
}

func (f fileEntry) displayName() string {
	for _, candidate := range []string{f.ShortName, f.Name, filepath.Base(f.AbsolutePath)} {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && candidate != "." && candidate != string(filepath.Separator) {
			return strings.ReplaceAll(strings.ReplaceAll(candidate, "/", " "), `\`, " ")
		}
	}
	return ""
}

func sanitizeStablePart(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isVideo(filename string) bool {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".mkv", ".mp4", ".avi", ".mov", ".wmv", ".flv", ".m4v", ".webm", ".mpg", ".mpeg", ".ts", ".m2ts", ".vob", ".3gp":
		return true
	default:
		return false
	}
}
