package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Native Apple AirScan / Mopria eSCL (v2.63) server backed directly by scanFlatbedTCP.
// Works with macOS Image Capture, Preview, Windows Scan, Android Mopria Scan, and sane-airscan.

const (
	esclDefaultUUID = "20130a33-09e2-3069-554d-dd96fbd9c593"
	esclMaxWidth300 = 2550 // 8.50 in (215.9 mm) in 1/300 inch units
	esclMaxHeight300 = 3508 // 11.69 in (297.0 mm) in 1/300 inch units
	esclMinDim300   = 118  // ~10 mm
)

type esclScanRegion struct {
	ContentRegionUnits string `xml:"ContentRegionUnits"`
	XOffset            int    `xml:"XOffset"`
	YOffset            int    `xml:"YOffset"`
	Width              int    `xml:"Width"`
	Height             int    `xml:"Height"`
}

type esclScanSettings struct {
	Version           string           `xml:"Version"`
	Intent            string           `xml:"Intent"`
	InputSource       string           `xml:"InputSource"`
	ColorMode         string           `xml:"ColorMode"`
	DocumentFormat    string           `xml:"DocumentFormat"`
	DocumentFormatExt string           `xml:"DocumentFormatExt"`
	XResolution       int              `xml:"XResolution"`
	YResolution       int              `xml:"YResolution"`
	ScanRegions       []esclScanRegion `xml:"ScanRegions>ScanRegion"`
}

type esclJob struct {
	id         string
	createdAt  time.Time
	format     string
	state      string // Pending, Processing, Completed, Canceled, Aborted
	reason     string
	cancel     context.CancelFunc
	done       chan struct{}
	docBytes   []byte
	widthPx    int
	heightPx   int
	bytesLine  int
	delivered  bool
	err        error
}

type esclManager struct {
	srv  *Server
	uuid string

	mu   sync.Mutex
	jobs map[string]*esclJob
}

func newESCLManager(srv *Server) *esclManager {
	m := &esclManager{
		srv:  srv,
		uuid: envOr("ESCL_UUID", esclDefaultUUID),
		jobs: make(map[string]*esclJob),
	}
	go m.reapLoop()
	return m
}

func (m *esclManager) reapLoop() {
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		cutoff := time.Now().Add(-5 * time.Minute)
		m.mu.Lock()
		for id, j := range m.jobs {
			if j.createdAt.Before(cutoff) && j.state != "Processing" {
				delete(m.jobs, id)
			}
		}
		m.mu.Unlock()
	}
}

func nearestSupportedDPI(dpi int) int {
	if dpi <= 0 {
		return 300
	}
	supported := []int{75, 100, 150, 200, 300, 600}
	best := supported[0]
	bestDiff := int(math.Abs(float64(dpi - best)))
	for _, s := range supported[1:] {
		if d := int(math.Abs(float64(dpi - s))); d < bestDiff {
			best = s
			bestDiff = d
		}
	}
	return best
}

func (m *esclManager) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if host == "" {
		host = "print.local"
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<scan:ScannerCapabilities xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03" xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm">
  <pwg:Version>2.63</pwg:Version>
  <pwg:MakeAndModel>Samsung SCX-3400 (Proxy)</pwg:MakeAndModel>
  <pwg:SerialNumber>SCX3400-PROXY</pwg:SerialNumber>
  <scan:UUID>%s</scan:UUID>
  <scan:AdminURI>http://%s/</scan:AdminURI>
  <scan:Platen>
    <scan:PlatenInputCaps>
      <scan:MinWidth>%d</scan:MinWidth>
      <scan:MaxWidth>%d</scan:MaxWidth>
      <scan:MinHeight>%d</scan:MinHeight>
      <scan:MaxHeight>%d</scan:MaxHeight>
      <scan:MaxScanRegions>1</scan:MaxScanRegions>
      <scan:SettingProfiles>
        <scan:SettingProfile>
          <scan:ColorModes>
            <scan:ColorMode>RGB24</scan:ColorMode>
            <scan:ColorMode>Grayscale8</scan:ColorMode>
            <scan:ColorMode>BlackAndWhite1</scan:ColorMode>
          </scan:ColorModes>
          <scan:DocumentFormats>
            <pwg:DocumentFormat>image/jpeg</pwg:DocumentFormat>
            <pwg:DocumentFormat>application/pdf</pwg:DocumentFormat>
            <pwg:DocumentFormat>image/png</pwg:DocumentFormat>
            <scan:DocumentFormatExt>image/jpeg</scan:DocumentFormatExt>
            <scan:DocumentFormatExt>application/pdf</scan:DocumentFormatExt>
            <scan:DocumentFormatExt>image/png</scan:DocumentFormatExt>
          </scan:DocumentFormats>
          <scan:SupportedResolutions>
            <scan:DiscreteResolutions>
              <scan:DiscreteResolution><scan:XResolution>75</scan:XResolution><scan:YResolution>75</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>100</scan:XResolution><scan:YResolution>100</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>150</scan:XResolution><scan:YResolution>150</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>200</scan:XResolution><scan:YResolution>200</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>300</scan:XResolution><scan:YResolution>300</scan:YResolution></scan:DiscreteResolution>
              <scan:DiscreteResolution><scan:XResolution>600</scan:XResolution><scan:YResolution>600</scan:YResolution></scan:DiscreteResolution>
            </scan:DiscreteResolutions>
          </scan:SupportedResolutions>
          <scan:ColorSpaces>
            <scan:ColorSpace>sRGB</scan:ColorSpace>
          </scan:ColorSpaces>
          <scan:CcdChannels>
            <scan:CcdChannel>NTSC</scan:CcdChannel>
          </scan:CcdChannels>
        </scan:SettingProfile>
      </scan:SettingProfiles>
      <scan:SupportedIntents>
        <scan:Intent>Document</scan:Intent>
        <scan:Intent>Photo</scan:Intent>
        <scan:Intent>Preview</scan:Intent>
        <scan:Intent>TextAndGraphic</scan:Intent>
      </scan:SupportedIntents>
      <scan:MaxOpticalXResolution>600</scan:MaxOpticalXResolution>
      <scan:MaxOpticalYResolution>600</scan:MaxOpticalYResolution>
      <scan:RiskyLeftMargin>0</scan:RiskyLeftMargin>
      <scan:RiskyRightMargin>0</scan:RiskyRightMargin>
      <scan:RiskyTopMargin>0</scan:RiskyTopMargin>
      <scan:RiskyBottomMargin>0</scan:RiskyBottomMargin>
    </scan:PlatenInputCaps>
  </scan:Platen>
</scan:ScannerCapabilities>
`, m.uuid, host, esclMinDim300, esclMaxWidth300, esclMinDim300, esclMaxHeight300)

	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (m *esclManager) handleStatus(w http.ResponseWriter, _ *http.Request) {
	st := m.srv.getStatus(false)
	pwgState := "Idle"
	if !st.ScanReady {
		pwgState = "Stopped"
	} else if st.ScannerBusy {
		pwgState = "Processing"
	}

	var jobsXML strings.Builder
	m.mu.Lock()
	for _, j := range m.jobs {
		age := int(time.Since(j.createdAt).Seconds())
		completed := 0
		toTransfer := 1
		if j.delivered {
			completed = 1
			toTransfer = 0
		} else if j.state == "Canceled" || j.state == "Aborted" {
			toTransfer = 0
		}
		fmt.Fprintf(&jobsXML, `
    <scan:JobInfo>
      <pwg:JobUri>/eSCL/ScanJobs/%s</pwg:JobUri>
      <pwg:JobUuid>%s</pwg:JobUuid>
      <scan:Age>%d</scan:Age>
      <pwg:ImagesCompleted>%d</pwg:ImagesCompleted>
      <pwg:ImagesToTransfer>%d</pwg:ImagesToTransfer>
      <pwg:JobState>%s</pwg:JobState>
      <pwg:JobStateReasons>
        <pwg:JobStateReason>%s</pwg:JobStateReason>
      </pwg:JobStateReasons>
    </scan:JobInfo>`, j.id, j.id, age, completed, toTransfer, j.state, j.reason)
	}
	m.mu.Unlock()

	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<scan:ScannerStatus xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03" xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm">
  <pwg:Version>2.63</pwg:Version>
  <pwg:State>%s</pwg:State>
  <scan:Jobs>%s
  </scan:Jobs>
</scan:ScannerStatus>
`, pwgState, jobsXML.String())

	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (m *esclManager) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		http.Error(w, "Could not read request body", http.StatusBadRequest)
		return
	}

	var settings esclScanSettings
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := xml.Unmarshal(raw, &settings); err != nil {
			http.Error(w, "Invalid ScanSettings XML", http.StatusBadRequest)
			return
		}
	}

	if settings.InputSource != "" && !strings.EqualFold(settings.InputSource, "Platen") {
		http.Error(w, "Only Platen input source is supported", http.StatusConflict)
		return
	}

	mode := "Color"
	switch strings.ToLower(strings.TrimSpace(settings.ColorMode)) {
	case "grayscale8":
		mode = "Gray"
	case "blackandwhite1":
		mode = "Lineart"
	}

	dpi := settings.XResolution
	if dpi == 0 {
		dpi = settings.YResolution
	}
	if dpi == 0 && strings.EqualFold(settings.Intent, "Preview") {
		dpi = 75
	}
	dpi = nearestSupportedDPI(dpi)

	format := strings.TrimSpace(settings.DocumentFormatExt)
	if format == "" {
		format = strings.TrimSpace(settings.DocumentFormat)
	}
	switch strings.ToLower(format) {
	case "application/pdf":
		format = "application/pdf"
	case "image/png":
		format = "image/png"
	default:
		format = "image/jpeg"
	}

	offXMM, offYMM := 0.0, 0.0
	widthMM, heightMM := 215.9, 297.0
	if len(settings.ScanRegions) > 0 {
		reg := settings.ScanRegions[0]
		if reg.Width > 0 && reg.Height > 0 {
			offXMM = float64(reg.XOffset) / 300.0 * 25.4
			offYMM = float64(reg.YOffset) / 300.0 * 25.4
			widthMM = float64(reg.Width) / 300.0 * 25.4
			heightMM = float64(reg.Height) / 300.0 * 25.4
		}
	}

	if !m.srv.scanMu.TryLock() {
		http.Error(w, "Scanner busy", http.StatusServiceUnavailable)
		return
	}

	if !tcpOpen(m.srv.cfg.PrinterIP, m.srv.cfg.ScannerPort, 2*time.Second) {
		m.srv.scanMu.Unlock()
		http.Error(w, "Scanner offline", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	job := &esclJob{
		id:        newID(8),
		createdAt: time.Now(),
		format:    format,
		state:     "Processing",
		reason:    "JobScanning",
		cancel:    cancel,
		done:      make(chan struct{}),
	}

	m.mu.Lock()
	m.jobs[job.id] = job
	m.mu.Unlock()

	m.srv.statusMu.Lock()
	m.srv.scannerBusy = true
	m.srv.statusMu.Unlock()

	go func() {
		defer func() {
			cancel()
			m.srv.statusMu.Lock()
			m.srv.scannerBusy = false
			m.srv.statusMu.Unlock()
			m.srv.scanMu.Unlock()
			close(job.done)
		}()

		t0 := time.Now()
		im, err := scanFlatbedTCP(ctx, m.srv.cfg.PrinterIP, m.srv.cfg.ScannerPort, mode, dpi, offXMM, offYMM, widthMM, heightMM)
		if err != nil {
			m.mu.Lock()
			job.err = err
			if ctx.Err() == context.Canceled {
				job.state = "Canceled"
				job.reason = "JobCanceledByUser"
			} else {
				job.state = "Aborted"
				job.reason = "AbortedBySystem"
			}
			m.mu.Unlock()
			log.Printf("escl job %s failed: %v", job.id, err)
			return
		}

		encoded, err := encodeESCLDocument(im, mode, dpi, format)
		if err != nil {
			m.mu.Lock()
			job.err = err
			job.state = "Aborted"
			job.reason = "AbortedBySystem"
			m.mu.Unlock()
			return
		}

		b := im.Bounds()
		bpl := b.Dx() * 3
		if mode == "Gray" || mode == "Lineart" {
			bpl = b.Dx()
		}
		m.mu.Lock()
		job.docBytes = encoded
		job.widthPx = b.Dx()
		job.heightPx = b.Dy()
		job.bytesLine = bpl
		job.reason = "JobScanningAndTransferring"
		m.mu.Unlock()
		log.Printf("escl job %s: %s %dDPI %s (%dx%d, %d KB) in %.2fs", job.id, mode, dpi, format, b.Dx(), b.Dy(), len(encoded)/1024, time.Since(t0).Seconds())
	}()

	host := r.Host
	if host == "" {
		host = "print.local"
	}
	w.Header().Set("Location", fmt.Sprintf("http://%s/eSCL/ScanJobs/%s", host, job.id))
	w.WriteHeader(http.StatusCreated)
}

func encodeESCLDocument(im image.Image, mode string, dpi int, format string) ([]byte, error) {
	gray := mode == "Gray" || mode == "Lineart"
	var buf bytes.Buffer

	switch format {
	case "image/png":
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(&buf, im); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil

	case "application/pdf":
		var jbuf bytes.Buffer
		if gray {
			if err := jpeg.Encode(&jbuf, toGrayImage(im), &jpeg.Options{Quality: 88}); err != nil {
				return nil, err
			}
		} else {
			if err := jpeg.Encode(&jbuf, flattenToWhite(im), &jpeg.Options{Quality: 88}); err != nil {
				return nil, err
			}
		}
		b := im.Bounds()
		page := pdfImagePage{
			JPEG:      jbuf.Bytes(),
			WidthPx:   b.Dx(),
			HeightPx:  b.Dy(),
			WidthPt:   float64(b.Dx()) / float64(dpi) * 72.0,
			HeightPt:  float64(b.Dy()) / float64(dpi) * 72.0,
			Grayscale: gray,
		}
		if err := writeImagesPDF([]pdfImagePage{page}, &buf); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil

	default: // image/jpeg
		if gray {
			if err := jpeg.Encode(&buf, toGrayImage(im), &jpeg.Options{Quality: 90}); err != nil {
				return nil, err
			}
		} else {
			if err := jpeg.Encode(&buf, flattenToWhite(im), &jpeg.Options{Quality: 90}); err != nil {
				return nil, err
			}
		}
		return buf.Bytes(), nil
	}
}

func (m *esclManager) handleNextDocument(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}

	select {
	case <-job.done:
	case <-r.Context().Done():
		job.cancel()
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if job.delivered {
		// eSCL spec: second NextDocument returns 404 to signal end of job
		http.NotFound(w, r)
		return
	}
	if job.err != nil || len(job.docBytes) == 0 {
		http.Error(w, fmt.Sprintf("Scan failed: %v", job.err), http.StatusInternalServerError)
		return
	}

	data := job.docBytes
	format := job.format
	job.delivered = true
	job.docBytes = nil // free memory right away
	job.state = "Completed"
	job.reason = "JobCompletedSuccessfully"

	w.Header().Set("Content-Type", format)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (m *esclManager) handleImageInfo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	<-job.done

	m.mu.Lock()
	wPx, hPx, bpl := job.widthPx, job.heightPx, job.bytesLine
	m.mu.Unlock()

	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<scan:ScanImageInfo xmlns:scan="http://schemas.hp.com/imaging/escl/2011/05/03" xmlns:pwg="http://www.pwg.org/schemas/2010/12/sm">
  <pwg:JobUri>/eSCL/ScanJobs/%s</pwg:JobUri>
  <pwg:JobUuid>%s</pwg:JobUuid>
  <scan:ActualWidth>%d</scan:ActualWidth>
  <scan:ActualHeight>%d</scan:ActualHeight>
  <scan:ActualBytesPerLine>%d</scan:ActualBytesPerLine>
</scan:ScanImageInfo>
`, id, id, wPx, hPx, bpl)

	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (m *esclManager) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	job, ok := m.jobs[id]
	if ok {
		job.cancel()
		job.docBytes = nil
		if job.state != "Completed" {
			job.state = "Canceled"
			job.reason = "JobCanceledByUser"
		}
		delete(m.jobs, id)
	}
	m.mu.Unlock()

	if !ok {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
}
