package handler

import (
	"bufio"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/qazer2687/b1n/internal/config"
)

const recentEventLimit = 1000

type Handler struct {
	cfg       *config.Config
	templates *template.Template
	static    embed.FS
	uploadSem chan struct{}
	logMu     sync.Mutex
	totalMu   sync.Mutex
	active    atomic.Int64
}

func New(cfg *config.Config, static embed.FS, templates *template.Template) *Handler {
	return &Handler{
		cfg:       cfg,
		templates: templates,
		static:    static,
		uploadSem: make(chan struct{}, cfg.MaxUploads),
	}
}

type throttledWriter struct {
	w    io.Writer
	rate int64
}

func (t *throttledWriter) Write(p []byte) (int, error) {
	if t.rate > 0 {
		time.Sleep(time.Duration(len(p)) * time.Second / time.Duration(t.rate))
	}
	return t.w.Write(p)
}

type eventLog struct {
	Time      time.Time `json:"time"`
	Type      string    `json:"type"`
	ID        string    `json:"id,omitempty"`
	Size      int64     `json:"size,omitempty"`
	Remote    string    `json:"remote,omitempty"`
	Forwarded string    `json:"forwarded,omitempty"`
	UserAgent string    `json:"user_agent,omitempty"`
}

type adminData struct {
	BaseURL        string
	Flash          string
	ShowAll        bool
	Stats          adminStats
	Files          []adminFile
	Events         []eventLog
	EventLogEvents int64
}

type adminStats struct {
	MaxTotal       int64
	Total          int64
	Remaining      int64
	UploadedBytes  int64
	TempBytes      int64
	EventLogBytes  int64
	UploadedFiles  int64
	TempFiles      int64
	OtherFiles     int64
	ActiveUploads  int64
	MaxUploads     int64
	MaxFileSize    int64
	UploadRate     int64
	FilesystemFree uint64
}

type adminFile struct {
	ID       string
	Size     int64
	Modified time.Time
}

func (h *Handler) HandleRoot(
	w http.ResponseWriter,
	r *http.Request,
) {
	if h.isAdminHost(r) {
		h.HandleAdmin(w, r)
		return
	}

	data, err := h.static.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Write(data)
}

func (h *Handler) isAdminHost(r *http.Request) bool {
	if h.cfg.AdminHost == "" {
		return false
	}

	host := r.Host
	if hostOnly, _, err := net.SplitHostPort(host); err == nil {
		host = hostOnly
	}

	return host == h.cfg.AdminHost
}

func (h *Handler) HandleUpload(
	w http.ResponseWriter,
	r *http.Request,
) {
	select {
	case h.uploadSem <- struct{}{}:
		h.active.Add(1)
		defer func() {
			<-h.uploadSem
			h.active.Add(-1)
		}()
	default:
		http.Error(w, "too many uploads", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.cfg.MaxFileSize)

	temp, err := os.CreateTemp(h.cfg.StoragePath, "_*")
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}

	hash := sha256.New()
	_, err = io.Copy(&throttledWriter{temp, h.cfg.UploadRate}, io.TeeReader(r.Body, hash))
	temp.Close()
	if err != nil {
		os.Remove(temp.Name())
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}

	id := hex.EncodeToString(hash.Sum(nil))
	finalPath := filepath.Join(h.cfg.StoragePath, id)

	if h.cfg.MaxTotalSize > 0 {
		h.totalMu.Lock()
		stats, _, err := h.snapshot()
		if err != nil {
			h.totalMu.Unlock()
			os.Remove(temp.Name())
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		if stats.Total > h.cfg.MaxTotalSize {
			h.totalMu.Unlock()
			os.Remove(temp.Name())
			http.Error(w, "storage full", http.StatusInsufficientStorage)
			return
		}
		if err := os.Rename(temp.Name(), finalPath); err != nil {
			h.totalMu.Unlock()
			os.Remove(temp.Name())
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		h.totalMu.Unlock()
	} else {
		if err := os.Rename(temp.Name(), finalPath); err != nil {
			os.Remove(temp.Name())
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
	}

	var size int64
	if info, err := os.Stat(finalPath); err == nil && !info.IsDir() {
		size = info.Size()
	}
	h.appendEvent(eventFromRequest(r, "upload", id, size))

	fmt.Fprint(w, id)
}

func (h *Handler) HandleDownload(
	w http.ResponseWriter,
	r *http.Request,
) {
	id := r.PathValue("id")
	if !validID(id) {
		http.NotFound(w, r)
		return
	}

	path := filepath.Join(h.cfg.StoragePath, id)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	http.ServeFile(w, r, path)
}

func (h *Handler) HandleAdmin(
	w http.ResponseWriter,
	r *http.Request,
) {
	if !h.isAdminHost(r) {
		http.NotFound(w, r)
		return
	}

	if h.templates == nil {
		http.Error(w, "admin unavailable", http.StatusInternalServerError)
		return
	}

	all := r.URL.Query().Get("events") == "all"
	stats, files, _ := h.snapshot()
	events, count := h.loadEvents(h.cfg.EventLogPath, all)

	var flash string
	switch r.URL.Query().Get("ok") {
	case "deleted":
		flash = "file deleted"
	case "error":
		flash = "delete failed"
	}

	data := adminData{
		BaseURL:        h.cfg.BaseURL,
		Flash:          flash,
		ShowAll:        all,
		Stats:          stats,
		Files:          files,
		Events:         events,
		EventLogEvents: count,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.templates.ExecuteTemplate(w, "admin.html", data); err != nil {
		http.Error(w, "admin unavailable", http.StatusInternalServerError)
		return
	}
}

func (h *Handler) HandleAdminDelete(
	w http.ResponseWriter,
	r *http.Request,
) {
	if !h.isAdminHost(r) {
		http.NotFound(w, r)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	id := r.FormValue("id")
	if !validID(id) {
		http.Redirect(w, r, "/?ok=error", http.StatusSeeOther)
		return
	}

	path := filepath.Join(h.cfg.StoragePath, id)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		http.Redirect(w, r, "/?ok=error", http.StatusSeeOther)
		return
	}

	if err := os.Remove(path); err != nil {
		http.Redirect(w, r, "/?ok=error", http.StatusSeeOther)
		return
	}

	h.appendEvent(eventFromRequest(r, "delete", id, info.Size()))
	http.Redirect(w, r, "/?ok=deleted", http.StatusSeeOther)
}

func (h *Handler) snapshot() (adminStats, []adminFile, error) {
	stats := adminStats{
		MaxTotal:      h.cfg.MaxTotalSize,
		ActiveUploads: h.active.Load(),
		MaxUploads:    int64(h.cfg.MaxUploads),
		MaxFileSize:   h.cfg.MaxFileSize,
		UploadRate:    h.cfg.UploadRate,
	}

	eventPath := filepath.Clean(h.cfg.EventLogPath)
	var files []adminFile
	entries, err := os.ReadDir(h.cfg.StoragePath)
	if err != nil {
		return stats, files, err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		fullPath := filepath.Clean(filepath.Join(h.cfg.StoragePath, entry.Name()))
		if fullPath == eventPath {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		switch {
		case strings.HasPrefix(entry.Name(), "_"):
			stats.TempBytes += info.Size()
			stats.TempFiles++
		case validID(entry.Name()):
			stats.UploadedBytes += info.Size()
			stats.UploadedFiles++
			files = append(files, adminFile{
				ID:       entry.Name(),
				Size:     info.Size(),
				Modified: info.ModTime(),
			})
		default:
			stats.OtherFiles++
		}
	}

	if h.cfg.StoragePath != "" {
		var st syscall.Statfs_t
		if syscall.Statfs(h.cfg.StoragePath, &st) == nil && st.Bavail > 0 && st.Bsize > 0 {
			stats.FilesystemFree = uint64(st.Bsize) * uint64(st.Bavail)
		}
	}

	if info, err := os.Stat(eventPath); err == nil && !info.IsDir() {
		stats.EventLogBytes = info.Size()
	}

	stats.Total = stats.UploadedBytes + stats.TempBytes
	if stats.MaxTotal > 0 && stats.Total < stats.MaxTotal {
		stats.Remaining = stats.MaxTotal - stats.Total
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Modified.After(files[j].Modified)
	})

	return stats, files, nil
}

func (h *Handler) loadEvents(path string, all bool) ([]eventLog, int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)

	var allEvents []eventLog
	var ring []eventLog
	pos := 0
	var count int64

	for sc.Scan() {
		var e eventLog
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			continue
		}

		count++

		if all {
			allEvents = append(allEvents, e)
			continue
		}

		if len(ring) < recentEventLimit {
			ring = append(ring, e)
			pos++
			continue
		}

		ring[pos%recentEventLimit] = e
		pos++
	}

	if all {
		return allEvents, count
	}

	display := make([]eventLog, len(ring))
	if len(ring) < recentEventLimit {
		for i := range ring {
			display[i] = ring[len(ring)-1-i]
		}
	} else {
		for i := range display {
			display[i] = ring[(pos-1-i)%recentEventLimit]
		}
	}

	return display, count
}

func (h *Handler) appendEvent(e eventLog) {
	if h.cfg.EventLogPath == "" {
		return
	}

	h.logMu.Lock()
	defer h.logMu.Unlock()

	if dir := filepath.Dir(h.cfg.EventLogPath); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return
		}
	}

	f, err := os.OpenFile(h.cfg.EventLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()

	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(e)
}

func eventFromRequest(r *http.Request, kind, id string, size int64) eventLog {
	ua := r.UserAgent()
	if len(ua) > 256 {
		ua = ua[:256]
	}
	return eventLog{
		Time:      time.Now().UTC(),
		Type:      kind,
		ID:        id,
		Size:      size,
		Remote:    r.RemoteAddr,
		Forwarded: strings.TrimSpace(r.Header.Get("X-Forwarded-For")),
		UserAgent: ua,
	}
}

func validID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

func (e eventLog) SizeText() string {
	return humanBytes(e.Size)
}

func (f adminFile) SizeText() string {
	return humanBytes(f.Size)
}

func humanBytes(n int64) string {
	if n < 0 {
		return "0 B"
	}
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}

	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	value := float64(n)
	for i, unit := range units {
		value /= 1024
		if value < 1024 || i == len(units)-1 {
			return fmt.Sprintf("%.2f %s", value, unit)
		}
	}

	return fmt.Sprintf("%.2f %s", value, units[len(units)-1])
}

func (s adminStats) TotalText() string {
	return humanBytes(s.Total)
}

func (s adminStats) MaxTotalText() string {
	if s.MaxTotal == 0 {
		return "unlimited"
	}
	return humanBytes(s.MaxTotal)
}

func (s adminStats) RemainingText() string {
	if s.MaxTotal == 0 {
		return "unlimited"
	}
	if s.Total >= s.MaxTotal {
		return "0 B"
	}
	return humanBytes(s.Remaining)
}

func (s adminStats) UploadedBytesText() string {
	return humanBytes(s.UploadedBytes)
}

func (s adminStats) TempBytesText() string {
	return humanBytes(s.TempBytes)
}

func (s adminStats) EventLogBytesText() string {
	return humanBytes(s.EventLogBytes)
}

func (s adminStats) MaxFileSizeText() string {
	if s.MaxFileSize == 0 {
		return "unlimited"
	}
	return humanBytes(s.MaxFileSize)
}

func (s adminStats) UploadRateText() string {
	if s.UploadRate == 0 {
		return "unlimited"
	}
	return humanBytes(s.UploadRate) + "/s"
}

func (s adminStats) FilesystemFreeText() string {
	if s.FilesystemFree == 0 {
		return "unknown"
	}
	return humanBytes(int64(s.FilesystemFree))
}
