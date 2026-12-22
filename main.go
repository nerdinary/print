package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

type Config struct {
	ListenAddr    string
	PrinterIP     string
	ScannerPort   int
	ScannerDevice string
	CupsPrinter   string
	DataDir       string
	TTL           time.Duration
	MaxUploadMB   int64
}

func loadConfig() Config {
	ip := envOr("PRINTER_IP", "192.168.1.50")
	scanPort := envInt("SCANNER_PORT", 9400)
	return Config{
		ListenAddr:    envOr("LISTEN_ADDR", ":80"),
		PrinterIP:     ip,
		ScannerPort:   scanPort,
		ScannerDevice: envOr("SCANNER_DEVICE", fmt.Sprintf("xerox_mfp:tcp %s %d", ip, scanPort)),
		CupsPrinter:   envOr("CUPS_PRINTER", "scx3400"),
		DataDir:       envOr("DATA_DIR", "/var/lib/print-appliance"),
		TTL:           time.Duration(envInt("TTL_SECONDS", 7200)) * time.Second,
		MaxUploadMB:   int64(envInt("MAX_UPLOAD_MB", 64)),
	}
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// ==================== Data Models ====================

type PrinterStatus struct {
	Online       bool   `json:"online"`
	PrintReady   bool   `json:"print_ready"`
	ScanReady    bool   `json:"scan_ready"`
	State        string `json:"state"`
	StateLabel   string `json:"state_label"`
	Message      string `json:"message"`
	Model        string `json:"model"`
	IP           string `json:"ip"`
	TonerPercent *int   `json:"toner_percent"`
	TonerPages   *int   `json:"toner_pages"`
	CupsState    string `json:"cups_state"`
	CupsEnabled  bool   `json:"cups_enabled"`
	CupsReason   string `json:"cups_reason"`
	ActiveJobs   int    `json:"active_jobs"`
	ScannerBusy  bool   `json:"scanner_busy"`
	CheckedAt    int64  `json:"checked_at"`
}

type DocMeta struct {
	ID         string  `json:"id"`
	Filename   string  `json:"filename"`
	Kind       string  `json:"kind"` // "pdf" or "image"
	PageCount  int     `json:"page_count"`
	Width      float64 `json:"width"`
	Height     float64 `json:"height"`
	Aspect     float64 `json:"aspect"`
	SizeBytes  int64   `json:"size_bytes"`
	UploadedAt int64   `json:"uploaded_at"`
}

type JobRecord struct {
	JobID       string `json:"job_id"`
	Filename    string `json:"filename"`
	Pages       int    `json:"pages"`
	PageSpec    string `json:"page_spec"`
	Copies      int    `json:"copies"`
	Paper       string `json:"paper"`
	Scaling     string `json:"scaling"`
	Orientation string `json:"orientation"`
	SubmittedAt int64  `json:"submitted_at"`
	Canceled    bool   `json:"canceled"`
	State       string `json:"state"`
	StatusText  string `json:"status_text"`
	CanCancel   bool   `json:"can_cancel"`
}

type ScanPage struct {
	ID         string `json:"id"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Mode       string `json:"mode"`
	Resolution int    `json:"resolution"`
	Area       string `json:"area"`
	Rev        int    `json:"rev"`
	ScannedAt  int64  `json:"scanned_at"`
}

type ScanSession struct {
	ID        string     `json:"id"`
	CreatedAt int64      `json:"created_at"`
	Pages     []ScanPage `json:"pages"`
}

// ==================== Server ====================

type Server struct {
	cfg        Config
	uploadsDir string
	scansDir   string

	statusMu    sync.Mutex
	statusCache *PrinterStatus
	statusTS    time.Time

	jobsMu     sync.Mutex
	recentJobs map[string]*JobRecord

	previewMu sync.Mutex

	scanMu      sync.Mutex
	scannerBusy bool
}

func NewServer(cfg Config) (*Server, error) {
	u := filepath.Join(cfg.DataDir, "uploads")
	s := filepath.Join(cfg.DataDir, "scans")
	if err := os.MkdirAll(u, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s, 0o755); err != nil {
		return nil, err
	}
	return &Server{
		cfg:        cfg,
		uploadsDir: u,
		scansDir:   s,
		recentJobs: make(map[string]*JobRecord),
	}, nil
}

var (
	idRe    = regexp.MustCompile(`^[a-f0-9]{12,32}$`)
	jobIDRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+-\d+$`)
)

func newID(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func tcpOpen(host string, port int, timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func runCmd(timeout time.Duration, name string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return out.String(), errb.String(), context.DeadlineExceeded
	}
	return out.String(), errb.String(), err
}

// ==================== Printer Status & SyncThru ====================

type syncthruInfo struct {
	Model          string
	HRDeviceStatus *int
	StatusMessages []string
	TonerPercent   *int
	TonerPages     *int
}

func (s *Server) fetchSyncThru() *syncthruInfo {
	client := &http.Client{Timeout: 2500 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://%s/sws/app/information/home/home.json", s.cfg.PrinterIP))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 65536))
	if err != nil {
		return nil
	}
	return parseSyncThru(string(raw))
}

func parseSyncThru(text string) *syncthruInfo {
	grabStr := func(block, key string) string {
		re := regexp.MustCompile(`\b` + key + `\s*:\s*"([^"]*)"`)
		if m := re.FindStringSubmatch(block); len(m) == 2 {
			return strings.TrimSpace(m[1])
		}
		return ""
	}
	grabInt := func(block, key string) *int {
		re := regexp.MustCompile(`\b` + key + `\s*:\s*(-?\d+)`)
		if m := re.FindStringSubmatch(block); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				return &n
			}
		}
		return nil
	}

	info := &syncthruInfo{
		Model:          grabStr(text, "model_name"),
		HRDeviceStatus: grabInt(text, "hrDeviceStatus"),
	}
	if info.Model == "" {
		info.Model = "Samsung SCX-3400 Series"
	}
	for i := 1; i <= 4; i++ {
		if msg := grabStr(text, fmt.Sprintf("status%d", i)); msg != "" {
			info.StatusMessages = append(info.StatusMessages, msg)
		}
	}
	tbRe := regexp.MustCompile(`(?s)toner_black\s*:\s*\{([^}]*)\}`)
	if m := tbRe.FindStringSubmatch(text); len(m) == 2 {
		info.TonerPercent = grabInt(m[1], "remaining")
		info.TonerPages = grabInt(m[1], "cnt")
	}
	return info
}

type cupsInfo struct {
	State      string
	Enabled    bool
	Reason     string
	ActiveJobs int
}

func (s *Server) getCupsInfo() cupsInfo {
	ci := cupsInfo{State: "unknown", Enabled: true}
	out, _, err := runCmd(5*time.Second, "lpstat", "-p", s.cfg.CupsPrinter, "-l")
	if err == nil {
		switch {
		case strings.Contains(out, "disabled since"):
			ci.Enabled = false
			ci.State = "disabled"
		case strings.Contains(out, "now printing"):
			ci.State = "printing"
		case strings.Contains(out, "is idle"):
			ci.State = "idle"
		}
		lines := strings.Split(out, "\n")
		for _, ln := range lines[1:] {
			st := strings.TrimSpace(ln)
			if st == "" {
				continue
			}
			if strings.HasPrefix(st, "Alerts:") {
				a := strings.TrimSpace(strings.TrimPrefix(st, "Alerts:"))
				if a != "" && a != "none" {
					ci.Reason = a
					break
				}
				continue
			}
			skip := false
			for _, pfx := range []string{"Form", "Content", "Printer", "Banner", "Charset", "Default", "Interface", "On ", "After ", "Users ", "Connection:", "queued"} {
				if strings.HasPrefix(st, pfx) {
					skip = true
					break
				}
			}
			if !skip {
				ci.Reason = st
				break
			}
		}
	}
	out2, _, err2 := runCmd(5*time.Second, "lpstat", "-W", "not-completed", "-o", s.cfg.CupsPrinter)
	if err2 == nil {
		for _, ln := range strings.Split(out2, "\n") {
			if strings.TrimSpace(ln) != "" {
				ci.ActiveJobs++
			}
		}
	}
	return ci
}

func (s *Server) getStatus(force bool) PrinterStatus {
	s.statusMu.Lock()
	if !force && s.statusCache != nil && time.Since(s.statusTS) < 8*time.Second {
		st := *s.statusCache
		busy := s.scannerBusy
		s.statusMu.Unlock()
		st.ScannerBusy = busy
		if busy && st.Online {
			st.State = "scanning"
			st.StateLabel = "Scanning"
		}
		return st
	}
	s.statusMu.Unlock()

	sws := s.fetchSyncThru()
	printOK := sws != nil || tcpOpen(s.cfg.PrinterIP, 631, 1500*time.Millisecond) || tcpOpen(s.cfg.PrinterIP, 9100, 1500*time.Millisecond)
	scanOK := tcpOpen(s.cfg.PrinterIP, s.cfg.ScannerPort, 1500*time.Millisecond)
	online := printOK || scanOK

	cups := s.getCupsInfo()
	if online && !cups.Enabled {
		_, _, _ = runCmd(5*time.Second, "cupsenable", s.cfg.CupsPrinter)
		cups = s.getCupsInfo()
	}

	s.statusMu.Lock()
	busy := s.scannerBusy
	s.statusMu.Unlock()

	model := "Samsung SCX-3400 Series"
	var tonerPct, tonerPages *int
	var msgs []string
	var hrStatus *int
	if sws != nil {
		model = sws.Model
		tonerPct = sws.TonerPercent
		tonerPages = sws.TonerPages
		msgs = sws.StatusMessages
		hrStatus = sws.HRDeviceStatus
	}

	state := "ready"
	label := "Ready"
	message := ""

	switch {
	case !online:
		state = "offline"
		label = "Offline"
		message = fmt.Sprintf("Printer not reachable at %s. Check power and Wi-Fi.", s.cfg.PrinterIP)
	case busy:
		state = "scanning"
		label = "Scanning"
		message = "Flatbed scan in progress."
	case cups.State == "printing" || cups.ActiveJobs > 0:
		state = "printing"
		label = "Printing"
		message = cups.Reason
		if message == "" {
			message = "Sending job to printer."
		}
	case (hrStatus != nil && (*hrStatus == 3 || *hrStatus == 5)) || len(msgs) > 0:
		state = "attention"
		if hrStatus != nil && *hrStatus == 5 {
			label = "Check printer"
		} else {
			label = "Attention"
		}
		if len(msgs) > 0 {
			message = strings.Join(msgs, "; ")
		} else {
			message = "Printer reports a warning."
		}
	case tonerPct != nil && *tonerPct <= 10:
		state = "attention"
		label = "Low toner"
		message = fmt.Sprintf("Black toner at %d%%.", *tonerPct)
	}

	st := PrinterStatus{
		Online:       online,
		PrintReady:   printOK,
		ScanReady:    scanOK,
		State:        state,
		StateLabel:   label,
		Message:      message,
		Model:        model,
		IP:           s.cfg.PrinterIP,
		TonerPercent: tonerPct,
		TonerPages:   tonerPages,
		CupsState:    cups.State,
		CupsEnabled:  cups.Enabled,
		CupsReason:   cups.Reason,
		ActiveJobs:   cups.ActiveJobs,
		ScannerBusy:  busy,
		CheckedAt:    time.Now().Unix(),
	}

	s.statusMu.Lock()
	s.statusCache = &st
	s.statusTS = time.Now()
	s.statusMu.Unlock()
	return st
}

// ==================== Cleanup ====================

func (s *Server) cleanupExpired() (removedDocs, removedScans int) {
	cutoff := time.Now().Add(-s.cfg.TTL)
	cleanDir := func(base string) int {
		entries, err := os.ReadDir(base)
		if err != nil {
			return 0
		}
		removed := 0
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			full := filepath.Join(base, e.Name())
			newest := time.Time{}
			_ = filepath.WalkDir(full, func(_ string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if info, ierr := d.Info(); ierr == nil && info.ModTime().After(newest) {
					newest = info.ModTime()
				}
				return nil
			})
			if !newest.IsZero() && newest.Before(cutoff) {
				_ = os.RemoveAll(full)
				removed++
			}
		}
		return removed
	}
	// Also remove stale flatbed preview image if older than TTL
	prevFile := filepath.Join(s.scansDir, "preview.jpg")
	if info, err := os.Stat(prevFile); err == nil && info.ModTime().Before(cutoff) {
		_ = os.Remove(prevFile)
	}
	return cleanDir(s.uploadsDir), cleanDir(s.scansDir)
}

func (s *Server) startCleanupLoop() {
	go func() {
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			d, sc := s.cleanupExpired()
			if d > 0 || sc > 0 {
				log.Printf("cleanup: removed %d expired uploads, %d expired scan sessions", d, sc)
			}
		}
	}()
}

// ==================== Printing Handlers ====================

func sanitizeFilename(name string) string {
	base := filepath.Base(name)
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' || r == ' ' {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "document"
	}
	return out
}

func (s *Server) docPath(id string) (string, error) {
	if !idRe.MatchString(id) {
		return "", errors.New("invalid document ID")
	}
	d := filepath.Join(s.uploadsDir, id)
	if _, err := os.Stat(d); err != nil {
		return "", errors.New("document not found or expired")
	}
	return d, nil
}

func (s *Server) loadDocMeta(id string) (*DocMeta, string, error) {
	d, err := s.docPath(id)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(filepath.Join(d, "meta.json"))
	if err != nil {
		return nil, "", err
	}
	var m DocMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", err
	}
	return &m, d, nil
}

func parsePDFInfo(pdfPath string) (pages int, width, height float64, encrypted bool, err error) {
	out, errb, rerr := runCmd(15*time.Second, "pdfinfo", pdfPath)
	if rerr != nil {
		if strings.Contains(strings.ToLower(errb), "password") || strings.Contains(strings.ToLower(errb), "encrypted") {
			return 0, 0, 0, true, nil
		}
		return 0, 0, 0, false, fmt.Errorf("could not inspect PDF: %s", strings.TrimSpace(errb))
	}
	width, height = 595.28, 841.89
	rot := 0
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "Pages:") {
			pages, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(ln, "Pages:")))
		} else if strings.HasPrefix(ln, "Page rot:") {
			rot, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(ln, "Page rot:")))
		} else if strings.HasPrefix(ln, "Page size:") {
			re := regexp.MustCompile(`([\d.]+)\s*x\s*([\d.]+)`)
			if m := re.FindStringSubmatch(ln); len(m) == 3 {
				width, _ = strconv.ParseFloat(m[1], 64)
				height, _ = strconv.ParseFloat(m[2], 64)
			}
		} else if strings.HasPrefix(ln, "Encrypted:") {
			val := strings.TrimSpace(strings.TrimPrefix(ln, "Encrypted:"))
			if strings.HasPrefix(strings.ToLower(val), "yes") && strings.Contains(strings.ToLower(val), "print:no") {
				encrypted = true
			}
		}
	}
	if rot%180 == 90 {
		width, height = height, width
	}
	return pages, width, height, encrypted, nil
}

func (s *Server) ensurePDFPreview(docDir string, pageNum int, thumb bool) (string, error) {
	prevDir := filepath.Join(docDir, "previews")
	_ = os.MkdirAll(prevDir, 0o755)
	target := filepath.Join(prevDir, fmt.Sprintf("page-%d.png", pageNum))
	if thumb {
		target = filepath.Join(prevDir, fmt.Sprintf("thumb-%d.png", pageNum))
	}
	if _, err := os.Stat(target); err == nil {
		return target, nil
	}

	fullPath := filepath.Join(prevDir, fmt.Sprintf("page-%d.png", pageNum))
	s.previewMu.Lock()
	defer s.previewMu.Unlock()

	if _, err := os.Stat(fullPath); err != nil {
		prefix := filepath.Join(prevDir, fmt.Sprintf("page-%d", pageNum))
		_, errb, rerr := runCmd(
			30*time.Second,
			"pdftoppm", "-png", "-r", "120",
			"-f", strconv.Itoa(pageNum),
			"-l", strconv.Itoa(pageNum),
			"-singlefile",
			filepath.Join(docDir, "source.pdf"),
			prefix,
		)
		if rerr != nil {
			return "", fmt.Errorf("render page %d: %s", pageNum, strings.TrimSpace(errb))
		}
	}
	if thumb {
		if _, err := os.Stat(target); err != nil {
			f, err := os.Open(fullPath)
			if err != nil {
				return "", err
			}
			im, _, err := image.Decode(f)
			f.Close()
			if err != nil {
				return "", err
			}
			if err := savePNG(target, resizeFit(im, 320, 450)); err != nil {
				return "", err
			}
		}
	}
	return target, nil
}

func (s *Server) handleUploadDoc(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadMB<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("Upload too large or malformed (max %d MB).", s.cfg.MaxUploadMB))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "No file uploaded.")
		return
	}
	defer file.Close()

	origName := sanitizeFilename(header.Filename)
	ext := strings.ToLower(filepath.Ext(origName))
	allowedImg := map[string]bool{
		".png": true, ".jpg": true, ".jpeg": true, ".webp": true,
		".bmp": true, ".gif": true, ".tif": true, ".tiff": true,
	}
	if ext != ".pdf" && !allowedImg[ext] {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("Unsupported file type '%s'. Upload a PDF or image (PNG, JPG, WebP, TIFF).", ext))
		return
	}

	docID := newID(8)
	docDir := filepath.Join(s.uploadsDir, docID)
	if err := os.MkdirAll(filepath.Join(docDir, "previews"), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not create upload directory.")
		return
	}
	cleanup := func() { _ = os.RemoveAll(docDir) }

	if ext == ".pdf" {
		srcPath := filepath.Join(docDir, "source.pdf")
		dst, err := os.Create(srcPath)
		if err != nil {
			cleanup()
			writeErr(w, http.StatusInternalServerError, "Could not save upload.")
			return
		}
		n, err := io.Copy(dst, file)
		dst.Close()
		if err != nil {
			cleanup()
			writeErr(w, http.StatusInternalServerError, "Could not read uploaded PDF.")
			return
		}
		pages, pw, ph, encrypted, err := parsePDFInfo(srcPath)
		if err != nil {
			cleanup()
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if encrypted {
			cleanup()
			writeErr(w, http.StatusBadRequest, "This PDF is password-protected or restricts printing. Unlock it before uploading.")
			return
		}
		if pages < 1 {
			cleanup()
			writeErr(w, http.StatusBadRequest, "This PDF has no pages.")
			return
		}
		aspect := 0.707
		if ph > 0 {
			aspect = pw / ph
		}
		meta := DocMeta{
			ID:         docID,
			Filename:   origName,
			Kind:       "pdf",
			PageCount:  pages,
			Width:      pw,
			Height:     ph,
			Aspect:     aspect,
			SizeBytes:  n,
			UploadedAt: time.Now().Unix(),
		}
		b, _ := json.Marshal(meta)
		_ = os.WriteFile(filepath.Join(docDir, "meta.json"), b, 0o644)

		// Pre-render page 1 for instant preview
		if _, err := s.ensurePDFPreview(docDir, 1, false); err != nil {
			cleanup()
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_, _ = s.ensurePDFPreview(docDir, 1, true)
		writeJSON(w, http.StatusOK, meta)
		return
	}

	// Image upload
	rawBytes, err := io.ReadAll(file)
	if err != nil {
		cleanup()
		writeErr(w, http.StatusBadRequest, "Could not read image.")
		return
	}
	decoded, _, err := image.Decode(bytes.NewReader(rawBytes))
	if err != nil {
		cleanup()
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("Could not decode image: %v", err))
		return
	}
	orient := readJPEGExifOrientation(rawBytes)
	rgba := applyOrientation(flattenToWhite(decoded), orient)
	srcPath := filepath.Join(docDir, "source.png")
	if err := savePNG(srcPath, rgba); err != nil {
		cleanup()
		writeErr(w, http.StatusInternalServerError, "Could not store normalized image.")
		return
	}
	_ = savePNG(filepath.Join(docDir, "previews", "page-1.png"), resizeFit(rgba, 1400, 1400))
	_ = savePNG(filepath.Join(docDir, "previews", "thumb-1.png"), resizeFit(rgba, 320, 450))

	st, _ := os.Stat(srcPath)
	wPx, hPx := float64(rgba.Bounds().Dx()), float64(rgba.Bounds().Dy())
	aspect := 0.707
	if hPx > 0 {
		aspect = wPx / hPx
	}
	meta := DocMeta{
		ID:         docID,
		Filename:   origName,
		Kind:       "image",
		PageCount:  1,
		Width:      wPx,
		Height:     hPx,
		Aspect:     aspect,
		SizeBytes:  st.Size(),
		UploadedAt: time.Now().Unix(),
	}
	b, _ := json.Marshal(meta)
	_ = os.WriteFile(filepath.Join(docDir, "meta.json"), b, 0o644)
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleDocPreview(w http.ResponseWriter, r *http.Request, thumb bool) {
	id := r.PathValue("id")
	numStr := strings.TrimSuffix(r.PathValue("num"), ".png")
	pageNum, err := strconv.Atoi(numStr)
	if err != nil || pageNum < 1 {
		http.NotFound(w, r)
		return
	}
	meta, docDir, err := s.loadDocMeta(id)
	if err != nil || pageNum > meta.PageCount {
		http.NotFound(w, r)
		return
	}
	var path string
	if meta.Kind == "image" {
		if thumb {
			path = filepath.Join(docDir, "previews", "thumb-1.png")
		} else {
			path = filepath.Join(docDir, "previews", "page-1.png")
		}
	} else {
		path, err = s.ensurePDFPreview(docDir, pageNum, thumb)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, path)
}

func (s *Server) handleDeleteDoc(w http.ResponseWriter, r *http.Request) {
	d, err := s.docPath(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	_ = os.RemoveAll(d)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func parsePageSelection(spec string, total int) ([]int, error) {
	spec = strings.TrimSpace(strings.ToLower(spec))
	if spec == "" || spec == "all" {
		pages := make([]int, total)
		for i := range pages {
			pages[i] = i + 1
		}
		return pages, nil
	}
	seen := make(map[int]bool)
	var pages []int
	for _, raw := range strings.Split(spec, ",") {
		part := strings.TrimSpace(raw)
		if part == "" {
			continue
		}
		if strings.Contains(part, "-") {
			halves := strings.SplitN(part, "-", 2)
			a, err1 := strconv.Atoi(strings.TrimSpace(halves[0]))
			b, err2 := strconv.Atoi(strings.TrimSpace(halves[1]))
			if err1 != nil || err2 != nil || a < 1 || b > total || a > b {
				return nil, fmt.Errorf("page range '%s' is outside 1–%d", part, total)
			}
			for p := a; p <= b; p++ {
				if !seen[p] {
					seen[p] = true
					pages = append(pages, p)
				}
			}
		} else {
			p, err := strconv.Atoi(part)
			if err != nil || p < 1 || p > total {
				return nil, fmt.Errorf("page '%s' is outside 1–%d", part, total)
			}
			if !seen[p] {
				seen[p] = true
				pages = append(pages, p)
			}
		}
	}
	if len(pages) == 0 {
		return nil, errors.New("select at least one page to print")
	}
	return pages, nil
}

func extractPDFPages(srcPDF, outPDF string, pages []int) error {
	tmpDir, err := os.MkdirTemp("", "pdfsplit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	var parts []string
	for idx, p := range pages {
		out := filepath.Join(tmpDir, fmt.Sprintf("p-%04d.pdf", idx))
		_, errb, rerr := runCmd(30*time.Second, "pdfseparate", "-f", strconv.Itoa(p), "-l", strconv.Itoa(p), srcPDF, out)
		if rerr != nil {
			return fmt.Errorf("extract page %d: %s", p, strings.TrimSpace(errb))
		}
		parts = append(parts, out)
	}
	if len(parts) == 1 {
		b, err := os.ReadFile(parts[0])
		if err != nil {
			return err
		}
		return os.WriteFile(outPDF, b, 0o644)
	}
	args := append(parts, outPDF)
	_, errb, rerr := runCmd(30*time.Second, "pdfunite", args...)
	if rerr != nil {
		return fmt.Errorf("combine pages: %s", strings.TrimSpace(errb))
	}
	return nil
}

func (s *Server) handlePrint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DocID       string `json:"doc_id"`
		Pages       string `json:"pages"`
		Copies      int    `json:"copies"`
		Scaling     string `json:"scaling"`
		Orientation string `json:"orientation"`
		Paper       string `json:"paper"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "Invalid JSON payload.")
		return
	}
	meta, docDir, err := s.loadDocMeta(req.DocID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if req.Copies == 0 {
		req.Copies = 1
	}
	if req.Copies < 1 || req.Copies > 99 {
		writeErr(w, http.StatusBadRequest, "Copies must be between 1 and 99.")
		return
	}
	if req.Scaling == "" {
		req.Scaling = "fit"
	}
	if req.Scaling != "fit" && req.Scaling != "fill" && req.Scaling != "actual" {
		writeErr(w, http.StatusBadRequest, "Invalid scaling option.")
		return
	}
	if req.Orientation == "" {
		req.Orientation = "auto"
	}
	if req.Orientation != "auto" && req.Orientation != "portrait" && req.Orientation != "landscape" {
		writeErr(w, http.StatusBadRequest, "Invalid orientation option.")
		return
	}
	if req.Paper == "" {
		req.Paper = "A4"
	}
	if req.Paper != "A4" && req.Paper != "Letter" {
		writeErr(w, http.StatusBadRequest, "Invalid paper size.")
		return
	}

	selected, err := parsePageSelection(req.Pages, meta.PageCount)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	status := s.getStatus(true)
	if !status.PrintReady {
		writeErr(w, http.StatusServiceUnavailable, fmt.Sprintf("Printer at %s is offline. Turn it on and try again.", s.cfg.PrinterIP))
		return
	}

	title := meta.Filename
	if len(title) > 80 {
		title = title[:80]
	}
	jobPDF := filepath.Join(docDir, fmt.Sprintf("job-%s.pdf", newID(4)))
	defer os.Remove(jobPDF)

	args := []string{"-d", s.cfg.CupsPrinter, "-n", strconv.Itoa(req.Copies), "-t", title, "-o", "media=" + req.Paper}

	if meta.Kind == "image" {
		if err := renderImageToPrintPDF(filepath.Join(docDir, "source.png"), jobPDF, req.Paper, req.Orientation, req.Scaling); err != nil {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Could not prepare image for printing: %v", err))
			return
		}
		args = append(args, "-o", "fit-to-page", jobPDF)
	} else {
		srcPDF := filepath.Join(docDir, "source.pdf")
		printFile := srcPDF
		allSequential := len(selected) == meta.PageCount
		if allSequential {
			for i, p := range selected {
				if p != i+1 {
					allSequential = false
					break
				}
			}
		}
		if !allSequential {
			if err := extractPDFPages(srcPDF, jobPDF, selected); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			printFile = jobPDF
		}
		switch req.Scaling {
		case "fit":
			args = append(args, "-o", "fit-to-page")
		case "fill":
			args = append(args, "-o", "print-scaling=fill")
		case "actual":
			args = append(args, "-o", "print-scaling=none")
		}
		switch req.Orientation {
		case "portrait":
			args = append(args, "-o", "orientation-requested=3")
		case "landscape":
			args = append(args, "-o", "orientation-requested=4")
		}
		args = append(args, printFile)
	}

	out, errb, rerr := runCmd(30*time.Second, "lp", args...)
	if rerr != nil {
		msg := strings.TrimSpace(errb)
		if msg == "" {
			msg = strings.TrimSpace(out)
		}
		if msg == "" {
			msg = "CUPS rejected the print job."
		}
		writeErr(w, http.StatusInternalServerError, msg)
		return
	}

	jobID := s.cfg.CupsPrinter + "-0"
	if m := regexp.MustCompile(`request id is (\S+)`).FindStringSubmatch(out); len(m) == 2 {
		jobID = m[1]
	}

	rec := &JobRecord{
		JobID:       jobID,
		Filename:    meta.Filename,
		Pages:       len(selected),
		PageSpec:    req.Pages,
		Copies:      req.Copies,
		Paper:       req.Paper,
		Scaling:     req.Scaling,
		Orientation: req.Orientation,
		SubmittedAt: time.Now().Unix(),
	}
	s.jobsMu.Lock()
	s.recentJobs[jobID] = rec
	if len(s.recentJobs) > 20 {
		type kv struct {
			id string
			ts int64
		}
		var list []kv
		for k, v := range s.recentJobs {
			list = append(list, kv{k, v.SubmittedAt})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ts < list[j].ts })
		for _, item := range list[:len(list)-20] {
			delete(s.recentJobs, item.id)
		}
	}
	s.jobsMu.Unlock()

	writeJSON(w, http.StatusOK, s.queryCupsJob(jobID))
}

func parseLpstatBlocks(output string) map[string]map[string]string {
	blocks := make(map[string]map[string]string)
	var cur string
	for _, raw := range strings.Split(output, "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if raw[0] != ' ' && raw[0] != '\t' {
			fields := strings.Fields(raw)
			if len(fields) > 0 {
				cur = fields[0]
				blocks[cur] = map[string]string{"status": "", "alerts": ""}
			}
		} else if cur != "" {
			st := strings.TrimSpace(raw)
			if strings.HasPrefix(st, "Status:") {
				blocks[cur]["status"] = strings.TrimSpace(strings.TrimPrefix(st, "Status:"))
			} else if strings.HasPrefix(st, "Alerts:") {
				blocks[cur]["alerts"] = strings.TrimSpace(strings.TrimPrefix(st, "Alerts:"))
			}
		}
	}
	return blocks
}

func (s *Server) queryCupsJob(jobID string) JobRecord {
	s.jobsMu.Lock()
	var rec JobRecord
	if existing, ok := s.recentJobs[jobID]; ok {
		rec = *existing
	} else {
		rec = JobRecord{JobID: jobID}
	}
	s.jobsMu.Unlock()

	outA, _, errA := runCmd(5*time.Second, "lpstat", "-W", "not-completed", "-l", "-o", s.cfg.CupsPrinter)
	if errA != nil {
		rec.State = "unknown"
		rec.StatusText = "Could not check CUPS queue."
		rec.CanCancel = false
		return rec
	}
	if blk, ok := parseLpstatBlocks(outA)[jobID]; ok {
		cups := s.getCupsInfo()
		stLine := blk["status"]
		low := strings.ToLower(stLine)
		switch {
		case strings.Contains(low, "held") || strings.Contains(low, "stopped"):
			rec.State = "error"
			rec.StatusText = stLine
			if rec.StatusText == "" {
				rec.StatusText = cups.Reason
			}
			if rec.StatusText == "" {
				rec.StatusText = "Job held by CUPS."
			}
		case cups.State == "printing" || strings.Contains(low, "sending") || strings.Contains(low, "processing"):
			rec.State = "processing"
			rec.StatusText = stLine
			if rec.StatusText == "" {
				rec.StatusText = "Sending pages to Samsung SCX-3400."
			}
		default:
			rec.State = "queued"
			rec.StatusText = stLine
			if rec.StatusText == "" {
				rec.StatusText = "Queued for printing."
			}
		}
		if a := blk["alerts"]; a != "" && a != "none" {
			rec.StatusText += " (" + a + ")"
		}
		rec.CanCancel = true
		return rec
	}

	outD, _, errD := runCmd(5*time.Second, "lpstat", "-W", "completed", "-l", "-o", s.cfg.CupsPrinter)
	if errD != nil {
		rec.State = "unknown"
		rec.StatusText = "Could not check CUPS job history."
		rec.CanCancel = false
		return rec
	}
	if blk, ok := parseLpstatBlocks(outD)[jobID]; ok {
		stLine := blk["status"]
		low := strings.ToLower(stLine)
		switch {
		case rec.Canceled || strings.Contains(low, "canceled"):
			rec.State = "canceled"
			rec.StatusText = "Canceled."
		case strings.Contains(low, "error") || strings.Contains(low, "failed"):
			rec.State = "error"
			rec.StatusText = stLine
		default:
			rec.State = "completed"
			rec.StatusText = "Printed."
		}
		rec.CanCancel = false
		return rec
	}

	if rec.Canceled {
		rec.State = "canceled"
		rec.StatusText = "Canceled."
	} else {
		rec.State = "unknown"
		rec.StatusText = "Status unavailable (job not found in CUPS)."
	}
	rec.CanCancel = false
	return rec
}

func (s *Server) handleListJobs(w http.ResponseWriter, _ *http.Request) {
	s.jobsMu.Lock()
	var ids []string
	for id := range s.recentJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return s.recentJobs[ids[i]].SubmittedAt > s.recentJobs[ids[j]].SubmittedAt
	})
	if len(ids) > 10 {
		ids = ids[:10]
	}
	s.jobsMu.Unlock()

	jobs := make([]JobRecord, 0, len(ids))
	for _, id := range ids {
		jobs = append(jobs, s.queryCupsJob(id))
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jid := r.PathValue("jobId")
	if !jobIDRe.MatchString(jid) {
		writeErr(w, http.StatusBadRequest, "Invalid job ID.")
		return
	}
	writeJSON(w, http.StatusOK, s.queryCupsJob(jid))
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	jid := r.PathValue("jobId")
	if !jobIDRe.MatchString(jid) {
		writeErr(w, http.StatusBadRequest, "Invalid job ID.")
		return
	}
	_, errb, err := runCmd(10*time.Second, "cancel", jid)
	s.jobsMu.Lock()
	if rec, ok := s.recentJobs[jid]; ok {
		rec.Canceled = true
	}
	s.jobsMu.Unlock()
	if err != nil && !strings.Contains(strings.ToLower(errb), "already completed") {
		writeErr(w, http.StatusBadRequest, strings.TrimSpace(errb))
		return
	}
	writeJSON(w, http.StatusOK, s.queryCupsJob(jid))
}

// ==================== Scanning Handlers ====================

func (s *Server) scanDir(sid string, create bool) (string, error) {
	if !idRe.MatchString(sid) {
		return "", errors.New("invalid scan session ID")
	}
	d := filepath.Join(s.scansDir, sid)
	if create {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
		sp := filepath.Join(d, "session.json")
		if _, err := os.Stat(sp); err != nil {
			sess := ScanSession{ID: sid, CreatedAt: time.Now().Unix(), Pages: []ScanPage{}}
			b, _ := json.Marshal(sess)
			if err := os.WriteFile(sp, b, 0o644); err != nil {
				return "", err
			}
		}
		return d, nil
	}
	if _, err := os.Stat(d); err != nil {
		return "", errors.New("scan session not found or expired")
	}
	return d, nil
}

func (s *Server) loadScanSession(sid string) (*ScanSession, string, error) {
	d, err := s.scanDir(sid, false)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(filepath.Join(d, "session.json"))
	if err != nil {
		return nil, "", err
	}
	var sess ScanSession
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, "", err
	}
	if sess.Pages == nil {
		sess.Pages = []ScanPage{}
	}
	return &sess, d, nil
}

func (s *Server) saveScanSession(d string, sess *ScanSession) error {
	b, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	tmp := filepath.Join(d, "session.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(d, "session.json"))
}

func (s *Server) handleCreateScanSession(w http.ResponseWriter, _ *http.Request) {
	sid := newID(8)
	if _, err := s.scanDir(sid, true); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not create scan session.")
		return
	}
	sess, _, err := s.loadScanSession(sid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleGetScanSession(w http.ResponseWriter, r *http.Request) {
	sess, _, err := s.loadScanSession(r.PathValue("sid"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleDeleteScanSession(w http.ResponseWriter, r *http.Request) {
	d, err := s.scanDir(r.PathValue("sid"), false)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	_ = os.RemoveAll(d)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleScanCapture(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	d, err := s.scanDir(sid, false)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}

	var req struct {
		Mode       string `json:"mode"`
		Resolution int    `json:"resolution"`
		Area       string `json:"area"`
		Crop       *struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
			W float64 `json:"w"`
			H float64 `json:"h"`
		} `json:"crop"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Mode == "" {
		req.Mode = "Color"
	}
	if req.Mode != "Color" && req.Mode != "Gray" && req.Mode != "Lineart" {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("Invalid scan mode '%s'.", req.Mode))
		return
	}
	if req.Resolution == 0 {
		req.Resolution = 300
	}
	validRes := map[int]bool{75: true, 100: true, 150: true, 200: true, 300: true, 600: true}
	if !validRes[req.Resolution] {
		writeErr(w, http.StatusBadRequest, "Resolution must be one of 75, 100, 150, 200, 300, or 600 DPI.")
		return
	}
	if req.Area == "" {
		req.Area = "A4"
	}
	offXMM, offYMM := 0.0, 0.0
	widthMM := 210.0
	heightMM := 297.0
	if req.Area == "Full" {
		widthMM = 216.0
	}
	if req.Crop != nil && req.Crop.W > 0 && req.Crop.H > 0 {
		offXMM = req.Crop.X
		offYMM = req.Crop.Y
		widthMM = req.Crop.W
		heightMM = req.Crop.H
		if widthMM < 10 || heightMM < 10 {
			writeErr(w, http.StatusBadRequest, "Crop region must be at least 10 × 10 mm.")
			return
		}
		req.Area = fmt.Sprintf("%d×%d mm", int(widthMM+0.5), int(heightMM+0.5))
	}

	if !s.scanMu.TryLock() {
		writeErr(w, http.StatusConflict, "Another scan is already in progress. Wait for it to finish.")
		return
	}
	s.statusMu.Lock()
	s.scannerBusy = true
	s.statusMu.Unlock()
	defer func() {
		s.statusMu.Lock()
		s.scannerBusy = false
		s.statusMu.Unlock()
		s.scanMu.Unlock()
	}()

	if !tcpOpen(s.cfg.PrinterIP, s.cfg.ScannerPort, 2*time.Second) {
		writeErr(w, http.StatusServiceUnavailable, fmt.Sprintf("Scanner not reachable at %s:%d. Turn on the printer and try again.", s.cfg.PrinterIP, s.cfg.ScannerPort))
		return
	}

	pid := newID(6)
	pngPath := filepath.Join(d, pid+".png")
	thumbPath := filepath.Join(d, pid+"-thumb.jpg")

	t0 := time.Now()
	scanCtx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()

	scannedImg, err := scanFlatbedTCP(scanCtx, s.cfg.PrinterIP, s.cfg.ScannerPort, req.Mode, req.Resolution, offXMM, offYMM, widthMM, heightMM)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeErr(w, http.StatusGatewayTimeout, "Scan timed out after 120 seconds. Check the printer display and try again.")
			return
		}
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Scan failed: %v", err))
		return
	}
	scanDur := time.Since(t0)

	if err := savePNG(pngPath, scannedImg); err != nil {
		_ = os.Remove(pngPath)
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Could not save scanned image: %v", err))
		return
	}
	wPx, hPx := scannedImg.Bounds().Dx(), scannedImg.Bounds().Dy()
	if err := saveJPEG(thumbPath, resizeFit(scannedImg, 480, 680), 86); err != nil {
		_ = os.Remove(pngPath)
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Could not build scan thumbnail: %v", err))
		return
	}
	log.Printf("scan: %s %dDPI %s (%dx%d) captured in %.2fs, total %.2fs", req.Mode, req.Resolution, req.Area, wPx, hPx, scanDur.Seconds(), time.Since(t0).Seconds())

	sess, _, err := s.loadScanSession(sid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	page := ScanPage{
		ID:         pid,
		Width:      wPx,
		Height:     hPx,
		Mode:       req.Mode,
		Resolution: req.Resolution,
		Area:       req.Area,
		Rev:        1,
		ScannedAt:  time.Now().Unix(),
	}
	sess.Pages = append(sess.Pages, page)
	if err := s.saveScanSession(d, sess); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"page": page, "session": sess})
}

func (s *Server) handleScanPreview(w http.ResponseWriter, r *http.Request) {
	if !s.scanMu.TryLock() {
		writeErr(w, http.StatusConflict, "Another scan is already in progress. Wait for it to finish.")
		return
	}
	s.statusMu.Lock()
	s.scannerBusy = true
	s.statusMu.Unlock()
	defer func() {
		s.statusMu.Lock()
		s.scannerBusy = false
		s.statusMu.Unlock()
		s.scanMu.Unlock()
	}()

	if !tcpOpen(s.cfg.PrinterIP, s.cfg.ScannerPort, 2*time.Second) {
		writeErr(w, http.StatusServiceUnavailable, fmt.Sprintf("Scanner not reachable at %s:%d. Turn on the printer and try again.", s.cfg.PrinterIP, s.cfg.ScannerPort))
		return
	}

	const bedWMM = 216.0
	const bedHMM = 297.0

	t0 := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	im, err := scanFlatbedTCP(ctx, s.cfg.PrinterIP, s.cfg.ScannerPort, "Color", 75, 0, 0, bedWMM, bedHMM)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Preview failed: %v", err))
		return
	}
	previewPath := filepath.Join(s.scansDir, "preview.jpg")
	if err := saveJPEG(previewPath, im, 85); err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Could not save preview: %v", err))
		return
	}
	b := im.Bounds()
	log.Printf("scan preview: 75DPI (%dx%d) in %.2fs", b.Dx(), b.Dy(), time.Since(t0).Seconds())
	writeJSON(w, http.StatusOK, map[string]any{
		"url":       fmt.Sprintf("/api/scan/preview.jpg?v=%d", time.Now().UnixMilli()),
		"width_mm":  bedWMM,
		"height_mm": bedHMM,
		"width_px":  b.Dx(),
		"height_px": b.Dy(),
	})
}

func (s *Server) handleScanPreviewImage(w http.ResponseWriter, r *http.Request) {
	p := filepath.Join(s.scansDir, "preview.jpg")
	if _, err := os.Stat(p); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, p)
}

func (s *Server) handleScanPageFile(w http.ResponseWriter, r *http.Request, thumb bool) {
	sid := r.PathValue("sid")
	pid := r.PathValue("pid")
	if !idRe.MatchString(pid) {
		http.NotFound(w, r)
		return
	}
	d, err := s.scanDir(sid, false)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(d, pid+".png")
	if thumb {
		path = filepath.Join(d, pid+"-thumb.jpg")
	}
	if _, err := os.Stat(path); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !thumb && r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scan-%s.png"`, pid))
	}
	http.ServeFile(w, r, path)
}

func (s *Server) handleScanRotate(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	pid := r.PathValue("pid")
	if !idRe.MatchString(pid) {
		writeErr(w, http.StatusBadRequest, "Invalid page ID.")
		return
	}
	var req struct {
		Degrees int `json:"degrees"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Degrees != 90 && req.Degrees != -90 && req.Degrees != 180 && req.Degrees != 270 {
		writeErr(w, http.StatusBadRequest, "Degrees must be 90, -90, or 180.")
		return
	}

	sess, d, err := s.loadScanSession(sid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	pngPath := filepath.Join(d, pid+".png")
	thumbPath := filepath.Join(d, pid+"-thumb.jpg")

	f, err := os.Open(pngPath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "Page image not found.")
		return
	}
	im, _, err := image.Decode(f)
	f.Close()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rot := rotateRGBA(flattenToWhite(im), req.Degrees)
	if err := savePNG(pngPath, rot); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	wPx, hPx, err := makeScanThumb(pngPath, thumbPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range sess.Pages {
		if sess.Pages[i].ID == pid {
			sess.Pages[i].Width = wPx
			sess.Pages[i].Height = hPx
			sess.Pages[i].Rev++
			break
		}
	}
	if err := s.saveScanSession(d, sess); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleScanReorder(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	var req struct {
		Order []string `json:"order"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "Invalid JSON payload.")
		return
	}
	sess, d, err := s.loadScanSession(sid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	byID := make(map[string]ScanPage, len(sess.Pages))
	for _, p := range sess.Pages {
		byID[p.ID] = p
	}
	if len(req.Order) != len(byID) {
		writeErr(w, http.StatusBadRequest, "Order does not match current pages.")
		return
	}
	seen := make(map[string]bool, len(req.Order))
	reordered := make([]ScanPage, 0, len(req.Order))
	for _, pid := range req.Order {
		p, ok := byID[pid]
		if !ok || seen[pid] {
			writeErr(w, http.StatusBadRequest, "Order does not match current pages.")
			return
		}
		seen[pid] = true
		reordered = append(reordered, p)
	}
	sess.Pages = reordered
	if err := s.saveScanSession(d, sess); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleScanDeletePage(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	pid := r.PathValue("pid")
	if !idRe.MatchString(pid) {
		writeErr(w, http.StatusBadRequest, "Invalid page ID.")
		return
	}
	sess, d, err := s.loadScanSession(sid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	kept := make([]ScanPage, 0, len(sess.Pages))
	for _, p := range sess.Pages {
		if p.ID != pid {
			kept = append(kept, p)
		}
	}
	sess.Pages = kept
	_ = s.saveScanSession(d, sess)
	_ = os.Remove(filepath.Join(d, pid+".png"))
	_ = os.Remove(filepath.Join(d, pid+"-thumb.jpg"))
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleScanDownload(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	format := strings.ToLower(r.URL.Query().Get("format"))
	if format == "" {
		format = "pdf"
	}
	if format != "pdf" && format != "png" && format != "jpg" {
		writeErr(w, http.StatusBadRequest, "Unsupported format.")
		return
	}

	sess, d, err := s.loadScanSession(sid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if len(sess.Pages) == 0 {
		writeErr(w, http.StatusBadRequest, "No scanned pages to download.")
		return
	}
	stamp := time.Now().Format("20060102-1504")

	if format == "pdf" {
		var pdfPages []pdfImagePage
		for _, p := range sess.Pages {
			f, err := os.Open(filepath.Join(d, p.ID+".png"))
			if err != nil {
				continue
			}
			im, _, err := image.Decode(f)
			f.Close()
			if err != nil {
				continue
			}
			b := im.Bounds()
			dpi := float64(p.Resolution)
			if dpi <= 0 {
				dpi = 300
			}
			gray := p.Mode == "Gray" || p.Mode == "Lineart"
			var jbuf bytes.Buffer
			if gray {
				_ = jpeg.Encode(&jbuf, toGrayImage(im), &jpeg.Options{Quality: 88})
			} else {
				_ = jpeg.Encode(&jbuf, flattenToWhite(im), &jpeg.Options{Quality: 88})
			}
			pdfPages = append(pdfPages, pdfImagePage{
				JPEG:      jbuf.Bytes(),
				WidthPx:   b.Dx(),
				HeightPx:  b.Dy(),
				WidthPt:   float64(b.Dx()) / dpi * 72.0,
				HeightPt:  float64(b.Dy()) / dpi * 72.0,
				Grayscale: gray,
			})
		}
		if len(pdfPages) == 0 {
			writeErr(w, http.StatusNotFound, "Scanned image files missing.")
			return
		}
		var out bytes.Buffer
		if err := writeImagesPDF(pdfPages, &out); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scan-%s.pdf"`, stamp))
		_, _ = w.Write(out.Bytes())
		return
	}

	// Single-page direct image download
	if len(sess.Pages) == 1 {
		src := filepath.Join(d, sess.Pages[0].ID+".png")
		if format == "png" {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scan-%s.png"`, stamp))
			http.ServeFile(w, r, src)
			return
		}
		f, err := os.Open(src)
		if err != nil {
			writeErr(w, http.StatusNotFound, "Scanned image missing.")
			return
		}
		im, _, err := image.Decode(f)
		f.Close()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		var jbuf bytes.Buffer
		_ = jpeg.Encode(&jbuf, flattenToWhite(im), &jpeg.Options{Quality: 92})
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scan-%s.jpg"`, stamp))
		_, _ = w.Write(jbuf.Bytes())
		return
	}

	// Multi-page ZIP archive
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	for i, p := range sess.Pages {
		src := filepath.Join(d, p.ID+".png")
		if format == "png" {
			raw, err := os.ReadFile(src)
			if err != nil {
				continue
			}
			zf, _ := zw.Create(fmt.Sprintf("page-%02d.png", i+1))
			_, _ = zf.Write(raw)
		} else {
			f, err := os.Open(src)
			if err != nil {
				continue
			}
			im, _, err := image.Decode(f)
			f.Close()
			if err != nil {
				continue
			}
			zf, _ := zw.Create(fmt.Sprintf("page-%02d.jpg", i+1))
			_ = jpeg.Encode(zf, flattenToWhite(im), &jpeg.Options{Quality: 92})
		}
	}
	_ = zw.Close()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scan-%s-%s.zip"`, stamp, format))
	_, _ = w.Write(zbuf.Bytes())
}

// ==================== Router & Main ====================

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	indexBytes, err := fs.ReadFile(webFS, "web/index.html")
	if err != nil {
		log.Fatalf("embedded index.html missing: %v", err)
	}
	staticSub, err := fs.Sub(webFS, "web/static")
	if err != nil {
		log.Fatalf("embedded static dir missing: %v", err)
	}

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexBytes)
	})
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticSub))))

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "time": time.Now().Unix()})
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.getStatus(r.URL.Query().Get("fresh") == "1"))
	})

	// Printing
	mux.HandleFunc("POST /api/docs", s.handleUploadDoc)
	mux.HandleFunc("GET /api/docs/{id}/page/{num}", func(w http.ResponseWriter, r *http.Request) {
		s.handleDocPreview(w, r, false)
	})
	mux.HandleFunc("GET /api/docs/{id}/thumb/{num}", func(w http.ResponseWriter, r *http.Request) {
		s.handleDocPreview(w, r, true)
	})
	mux.HandleFunc("DELETE /api/docs/{id}", s.handleDeleteDoc)
	mux.HandleFunc("POST /api/print", s.handlePrint)
	mux.HandleFunc("GET /api/jobs", s.handleListJobs)
	mux.HandleFunc("GET /api/jobs/{jobId}", s.handleGetJob)
	mux.HandleFunc("POST /api/jobs/{jobId}/cancel", s.handleCancelJob)

	// Scanning (Web UI)
	mux.HandleFunc("POST /api/scan/preview", s.handleScanPreview)
	mux.HandleFunc("GET /api/scan/preview.jpg", s.handleScanPreviewImage)
	mux.HandleFunc("POST /api/scan/sessions", s.handleCreateScanSession)
	mux.HandleFunc("GET /api/scan/sessions/{sid}", s.handleGetScanSession)
	mux.HandleFunc("DELETE /api/scan/sessions/{sid}", s.handleDeleteScanSession)
	mux.HandleFunc("POST /api/scan/sessions/{sid}/capture", s.handleScanCapture)
	mux.HandleFunc("GET /api/scan/sessions/{sid}/pages/{pid}/image", func(w http.ResponseWriter, r *http.Request) {
		s.handleScanPageFile(w, r, false)
	})
	mux.HandleFunc("GET /api/scan/sessions/{sid}/pages/{pid}/thumb", func(w http.ResponseWriter, r *http.Request) {
		s.handleScanPageFile(w, r, true)
	})
	mux.HandleFunc("POST /api/scan/sessions/{sid}/pages/{pid}/rotate", s.handleScanRotate)
	mux.HandleFunc("POST /api/scan/sessions/{sid}/reorder", s.handleScanReorder)
	mux.HandleFunc("DELETE /api/scan/sessions/{sid}/pages/{pid}", s.handleScanDeletePage)
	mux.HandleFunc("GET /api/scan/sessions/{sid}/download", s.handleScanDownload)

	// Native eSCL / AirScan (macOS Image Capture, Windows Scan, Android Mopria Scan)
	escl := newESCLManager(s)
	mux.HandleFunc("GET /eSCL/ScannerCapabilities", escl.handleCapabilities)
	mux.HandleFunc("GET /eSCL/ScannerStatus", escl.handleStatus)
	mux.HandleFunc("POST /eSCL/ScanJobs", escl.handleCreateJob)
	mux.HandleFunc("POST /eSCL/ScanJobs/", escl.handleCreateJob)
	mux.HandleFunc("GET /eSCL/ScanJobs/{id}/NextDocument", escl.handleNextDocument)
	mux.HandleFunc("GET /eSCL/ScanJobs/{id}/ScanImageInfo", escl.handleImageInfo)
	mux.HandleFunc("DELETE /eSCL/ScanJobs/{id}", escl.handleDeleteJob)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(strings.ToLower(r.URL.Path), "/escl") {
			rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
			mux.ServeHTTP(rec, r)
			if rec.code >= 400 && !strings.HasSuffix(r.URL.Path, "/NextDocument") {
				log.Printf("escl-http: %s %s -> %d (from %s)", r.Method, r.URL.Path, rec.code, r.RemoteAddr)
			}
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.code = code
	sr.ResponseWriter.WriteHeader(code)
}

func main() {
	cleanupOnly := flag.Bool("cleanup-only", false, "clean expired temporary files and exit")
	flag.Parse()

	cfg := loadConfig()
	srv, err := NewServer(cfg)
	if err != nil {
		log.Fatalf("init failed: %v", err)
	}

	if *cleanupOnly {
		d, sc := srv.cleanupExpired()
		fmt.Printf(`{"removed_docs":%d,"removed_scans":%d}`+"\n", d, sc)
		return
	}

	srv.startCleanupLoop()

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 15 * time.Second,
		WriteTimeout:      180 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.Printf("print-appliance listening on %s (printer %s, cups=%s)", cfg.ListenAddr, cfg.PrinterIP, cfg.CupsPrinter)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
