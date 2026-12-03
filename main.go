package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

const (
	renderDPI       = 150
	cropTop         = 310
	fallbackCropTop = 500

	apiURL = "https://api.ocr.space/Parse/Image"

	// 改成你自己的 OCR.space key
	ocrAPIKey = "xxx"

	popplerDirName = "poppler-26.09.0"
)

type OCRResponse struct {
	ParsedResults []struct {
		ParsedText   string `json:"ParsedText"`
		ErrorMessage string `json:"ErrorMessage"`
	} `json:"ParsedResults"`

	OCRExitCode                  int      `json:"OCRExitCode"`
	IsErroredOnProcessing        bool     `json:"IsErroredOnProcessing"`
	ErrorMessage                 []string `json:"ErrorMessage"`
	ErrorDetails                 string   `json:"ErrorDetails"`
	ProcessingTimeInMilliseconds string   `json:"ProcessingTimeInMilliseconds"`
}

type XCRResult struct {
	XCR        string
	ArriveDate string
	RawText    string
}

type ProcessResult struct {
	Source      string
	XCR         string
	ArriveDate  string
	Destination string
	Status      string
	Error       string
	Elapsed     time.Duration
	OCRMillis   string
}

var (
	xcrRegex         = regexp.MustCompile(`(?i)\bXCR\s*([0-9]{6,10})\b`)
	arriveRegex      = regexp.MustCompile(`(?i)\bArrive\s*:\s*([0-9]{1,2}/[0-9]{1,2}/[0-9]{4})`)
	xcrFilenameRegex = regexp.MustCompile(`(?i)\bXCR[0-9]{6,10}\b`)
	monthSpaceRegex  = regexp.MustCompile(`\s+`)
)

type App struct {
	mw          *walk.MainWindow
	inputEdit   *walk.LineEdit
	archiveEdit *walk.LineEdit
	xcrEdit     *walk.TextEdit
	logEdit     *walk.TextEdit
	progressBar *walk.ProgressBar
	startBtn    *walk.PushButton
	checkBtn    *walk.PushButton
	stopBtn     *walk.PushButton
	statusLabel *walk.Label
	cancelFlag  atomic.Bool
}

func main() {
	app := &App{}

	if err := (MainWindow{
		AssignTo: &app.mw,
		Title:    "Josi XCR Check",
		MinSize:  Size{Width: 760, Height: 620},
		Size:     Size{Width: 860, Height: 700},
		Layout:   VBox{Margins: Margins{Left: 12, Top: 12, Right: 12, Bottom: 12}, Spacing: 8},
		Children: []Widget{
			Label{Text: "Incoming PDF folder"},
			Composite{
				Layout: HBox{Spacing: 6},
				Children: []Widget{
					LineEdit{AssignTo: &app.inputEdit},
					PushButton{
						Text:      "Browse...",
						OnClicked: func() { app.chooseFolder(app.inputEdit, "Select incoming PDF folder") },
					},
				},
			},
			Label{Text: "Archive folder"},
			Composite{
				Layout: HBox{Spacing: 6},
				Children: []Widget{
					LineEdit{AssignTo: &app.archiveEdit},
					PushButton{
						Text:      "Browse...",
						OnClicked: func() { app.chooseFolder(app.archiveEdit, "Select archive folder") },
					},
				},
			},
			Composite{
				Layout: HBox{Spacing: 8},
				Children: []Widget{
					PushButton{
						AssignTo:  &app.startBtn,
						Text:      "Start Processing",
						OnClicked: app.startIngest,
					},
					PushButton{
						AssignTo: &app.stopBtn,
						Text:     "Stop",
						Enabled:  false,
						OnClicked: func() {
							app.cancelFlag.Store(true)
							app.appendLog("Stop requested. Current file will finish first.")
						},
					},
					Label{
						AssignTo: &app.statusLabel,
						Text:     "Ready",
					},
				},
			},
			ProgressBar{
				AssignTo: &app.progressBar,
				MinValue: 0,
				MaxValue: 100,
				Value:    0,
			},

			HSeparator{},

			Label{Text: "Check XCRs (paste one or many XCR numbers)"},
			TextEdit{
				AssignTo: &app.xcrEdit,
				MinSize:  Size{Height: 90},
				VScroll:  true,
			},
			PushButton{
				AssignTo:  &app.checkBtn,
				Text:      "Check XCR List",
				OnClicked: app.startCheck,
			},

			HSeparator{},

			Label{Text: "Status / Log"},
			TextEdit{
				AssignTo: &app.logEdit,
				ReadOnly: true,
				VScroll:  true,
				HScroll:  true,
			},
		},
	}).Create(); err != nil {
		walk.MsgBox(nil, "Josi XCR Check", err.Error(), walk.MsgBoxIconError)
		return
	}

	app.mw.Run()
}

func (a *App) chooseFolder(target *walk.LineEdit, title string) {
	dlg := new(walk.FileDialog)
	dlg.Title = title
	dlg.InitialDirPath = target.Text()

	ok, err := dlg.ShowBrowseFolder(a.mw)
	if err != nil {
		a.errorBox(err)
		return
	}
	if ok {
		target.SetText(dlg.FilePath)
	}
}

func (a *App) startIngest() {
	inputDir := strings.TrimSpace(a.inputEdit.Text())
	archiveRoot := strings.TrimSpace(a.archiveEdit.Text())

	if inputDir == "" || archiveRoot == "" {
		a.errorBox(errors.New("please select both Incoming and Archive folders"))
		return
	}

	if ocrAPIKey == "" || ocrAPIKey == "CHANGE_ME" {
		a.errorBox(errors.New(`edit ocrAPIKey in main.go before building`))
		return
	}

	a.cancelFlag.Store(false)
	a.setBusy(true)
	a.logEdit.SetText("")
	a.progressBar.SetValue(0)
	a.statusLabel.SetText("Scanning PDFs...")

	go func() {
		err := a.runIngestGUI(inputDir, archiveRoot)

		a.mw.Synchronize(func() {
			a.setBusy(false)
			if err != nil {
				a.statusLabel.SetText("Finished with errors")
				a.appendLog("ERROR: " + err.Error())
			} else {
				a.statusLabel.SetText("Finished")
			}
		})
	}()
}

func (a *App) startCheck() {
	archiveRoot := strings.TrimSpace(a.archiveEdit.Text())
	raw := strings.TrimSpace(a.xcrEdit.Text())

	if archiveRoot == "" {
		a.errorBox(errors.New("please select Archive folder first"))
		return
	}
	if raw == "" {
		a.errorBox(errors.New("paste one or more XCR numbers first"))
		return
	}

	a.setBusy(true)
	a.appendLog("")
	a.appendLog("Checking XCRs...")

	go func() {
		index, err := buildXCRIndex(archiveRoot)
		if err != nil {
			a.mw.Synchronize(func() {
				a.setBusy(false)
				a.errorBox(err)
			})
			return
		}

		xcrs := uniqueXCRsFromText(raw)

		var lines []string
		found := 0
		missing := 0

		for _, xcr := range xcrs {
			if path, ok := index[xcr]; ok {
				found++
				lines = append(lines, fmt.Sprintf("%-14s  SCANNED     %s", xcr, path))
			} else {
				missing++
				lines = append(lines, fmt.Sprintf("%-14s  NOT SCANNED", xcr))
			}
		}

		lines = append(lines, "")
		lines = append(lines, fmt.Sprintf("Total=%d  Scanned=%d  Not scanned=%d", len(xcrs), found, missing))

		a.mw.Synchronize(func() {
			for _, line := range lines {
				a.appendLog(line)
			}
			a.statusLabel.SetText("Check complete")
			a.setBusy(false)
		})
	}()
}

func (a *App) runIngestGUI(inputDir, archiveRoot string) error {
	inputAbs, err := filepath.Abs(inputDir)
	if err != nil {
		return err
	}
	archiveAbs, err := filepath.Abs(archiveRoot)
	if err != nil {
		return err
	}

	if st, err := os.Stat(inputAbs); err != nil || !st.IsDir() {
		if err != nil {
			return fmt.Errorf("input directory: %w", err)
		}
		return fmt.Errorf("input path is not a directory")
	}

	if err := os.MkdirAll(archiveAbs, 0755); err != nil {
		return fmt.Errorf("create archive root: %w", err)
	}

	pdfs, err := collectPDFs(inputAbs, archiveAbs)
	if err != nil {
		return err
	}
	if len(pdfs) == 0 {
		a.mw.Synchronize(func() {
			a.appendLog("No PDF files found.")
			a.progressBar.SetValue(100)
		})
		return nil
	}

	a.mw.Synchronize(func() {
		a.appendLog(fmt.Sprintf("Found %d PDF(s)", len(pdfs)))
	})

	results := make([]ProcessResult, 0, len(pdfs))
	okCount := 0
	dupCount := 0
	failCount := 0

	for i, pdfPath := range pdfs {
		if a.cancelFlag.Load() {
			a.mw.Synchronize(func() {
				a.appendLog("Stopped by user.")
			})
			break
		}

		idx := i + 1
		base := filepath.Base(pdfPath)

		a.mw.Synchronize(func() {
			a.statusLabel.SetText(fmt.Sprintf("Processing %d / %d", idx, len(pdfs)))
			a.appendLog(fmt.Sprintf("[%d/%d] %s", idx, len(pdfs), base))
		})

		r := processAndArchive(pdfPath, archiveAbs)
		results = append(results, r)

		switch r.Status {
		case "OK":
			okCount++
		case "DUPLICATE", "DUPLICATE_CLEANED":
			dupCount++
		default:
			failCount++
		}

		progress := int(float64(idx) / float64(len(pdfs)) * 100.0)

		a.mw.Synchronize(func() {
			switch r.Status {
			case "OK":
				a.appendLog(fmt.Sprintf("  OK  %s  %s -> %s", r.XCR, r.ArriveDate, r.Destination))
			case "DUPLICATE":
				a.appendLog(fmt.Sprintf("  DUPLICATE  %s -> %s", r.XCR, r.Destination))
			case "DUPLICATE_CLEANED":
				a.appendLog(fmt.Sprintf("  RECOVERED  %s  verified identical; source cleaned", r.XCR))
			default:
				a.appendLog(fmt.Sprintf("  FAILED  %s", r.Error))
			}
			a.progressBar.SetValue(progress)
		})
	}

	reportPath, reportErr := writeCSVReport(archiveAbs, results)

	a.mw.Synchronize(func() {
		a.appendLog("")
		a.appendLog("========================================")
		a.appendLog(fmt.Sprintf("OK=%d  Duplicate=%d  Failed=%d", okCount, dupCount, failCount))
		if reportErr == nil && reportPath != "" {
			a.appendLog("Report: " + reportPath)
		} else if reportErr != nil {
			a.appendLog("Report warning: " + reportErr.Error())
		}
	})

	if failCount > 0 {
		return fmt.Errorf("%d file(s) failed", failCount)
	}

	return nil
}

func (a *App) setBusy(b bool) {
	a.startBtn.SetEnabled(!b)
	a.checkBtn.SetEnabled(!b)
	a.stopBtn.SetEnabled(b)
}

func (a *App) appendLog(s string) {
	old := a.logEdit.Text()
	if old == "" {
		a.logEdit.SetText(s)
	} else {
		a.logEdit.SetText(old + "\r\n" + s)
	}
	a.logEdit.SetTextSelection(len(a.logEdit.Text()), len(a.logEdit.Text()))
}

func (a *App) errorBox(err error) {
	walk.MsgBox(a.mw, "Josi XCR Check", err.Error(), walk.MsgBoxIconError)
}

// -----------------------------------------------------------------------------
// Core processing
// -----------------------------------------------------------------------------

func collectPDFs(inputRoot, archiveRoot string) ([]string, error) {
	var out []string

	err := filepath.WalkDir(inputRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if sameOrInside(path, archiveRoot) && !samePath(path, inputRoot) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(filepath.Ext(d.Name()), ".pdf") {
			out = append(out, path)
		}
		return nil
	})
	return out, err
}

func processAndArchive(pdfPath, archiveRoot string) ProcessResult {
	start := time.Now()
	r := ProcessResult{Source: pdfPath, Status: "FAILED"}

	result, ocrMillis, err := recognizePDF(pdfPath)
	r.Elapsed = time.Since(start)
	r.OCRMillis = ocrMillis
	if err != nil {
		r.Error = err.Error()
		return r
	}

	r.XCR = result.XCR
	r.ArriveDate = result.ArriveDate

	if r.XCR == "" {
		r.Error = "XCR not found"
		return r
	}
	if r.ArriveDate == "" {
		r.Error = "Arrive date not found"
		return r
	}

	arrive, err := time.Parse("02/01/2006", r.ArriveDate)
	if err != nil {
		r.Error = "invalid Arrive date: " + err.Error()
		return r
	}

	monthDir, err := resolveMonthDir(archiveRoot, arrive)
	if err != nil {
		r.Error = err.Error()
		return r
	}

	dayDir := filepath.Join(monthDir, arrive.Format("02.01.2006"))
	if err := os.MkdirAll(dayDir, 0755); err != nil {
		r.Error = "create day directory: " + err.Error()
		return r
	}

	dst := filepath.Join(dayDir, strings.ToUpper(r.XCR)+".pdf")
	r.Destination = dst

	if samePath(pdfPath, dst) {
		r.Status = "OK"
		return r
	}

	if _, err := os.Stat(dst); err == nil {
		// Recovery path: a previous run may have copied the destination but
		// failed to delete the still-open Windows source file. Only clean up
		// the source when both regular files are byte-identical by SHA-256.
		same, cmpErr := sameFileSHA256(pdfPath, dst)
		if cmpErr != nil {
			r.Error = "duplicate verify: " + cmpErr.Error()
			return r
		}
		if !same {
			r.Status = "DUPLICATE_CONFLICT"
			r.Error = "destination exists but content differs; source left untouched"
			return r
		}
		if err := removeRegularFileOnly(pdfPath); err != nil {
			r.Error = "verified duplicate, but source cleanup failed: " + err.Error()
			return r
		}
		r.Status = "DUPLICATE_CLEANED"
		return r
	} else if !os.IsNotExist(err) {
		r.Error = "check destination: " + err.Error()
		return r
	}

	if err := moveFile(pdfPath, dst); err != nil {
		r.Error = "move file: " + err.Error()
		return r
	}

	r.Status = "OK"
	return r
}

func recognizePDF(pdfPath string) (XCRResult, string, error) {
	pagePNG, err := renderFirstPage(pdfPath)
	if err != nil {
		return XCRResult{}, "", err
	}
	defer func() { _ = removeRegularFileOnly(pagePNG) }()

	result, processingTime, err := recognizeCrop(pagePNG, cropTop)
	if err != nil {
		return XCRResult{}, processingTime, err
	}

	// Most manifests fit in 310px. If one field is missing, retry once with
	// a taller crop instead of failing a whole document.
	if result.XCR == "" || result.ArriveDate == "" {
		fallback, fallbackMS, fallbackErr := recognizeCrop(pagePNG, fallbackCropTop)
		if fallbackErr == nil {
			if fallback.XCR != "" {
				result.XCR = fallback.XCR
			}
			if fallback.ArriveDate != "" {
				result.ArriveDate = fallback.ArriveDate
			}
			result.RawText += "\n--- FALLBACK OCR ---\n" + fallback.RawText
			processingTime = processingTime + "+" + fallbackMS
		}
	}

	return result, processingTime, nil
}

func recognizeCrop(pagePNG string, height int) (XCRResult, string, error) {
	cropPath, err := cropTopPNG(pagePNG, height)
	if err != nil {
		return XCRResult{}, "", err
	}
	defer func() { _ = removeRegularFileOnly(cropPath) }()

	text, processingTime, err := OCRSpace(cropPath)
	if err != nil {
		return XCRResult{}, processingTime, err
	}

	return extractFields(text), processingTime, nil
}

func renderFirstPage(pdfPath string) (string, error) {
	if err := requireRegularPDF(pdfPath); err != nil {
		return "", err
	}

	pdftoppmPath, err := findPdftoppm()
	if err != nil {
		return "", err
	}

	// Generate a unique temp FILE name and reuse its path as the pdftoppm prefix.
	// No temporary directory is created, and no directory deletion is performed.
	tmp, err := os.CreateTemp("", "xcr-render-*")
	if err != nil {
		return "", fmt.Errorf("create temp prefix: %w", err)
	}
	outputPrefix := tmp.Name()
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp prefix: %w", err)
	}
	if err := removeRegularFileOnly(outputPrefix); err != nil {
		return "", fmt.Errorf("remove temp prefix: %w", err)
	}

	cmd := exec.Command(
		pdftoppmPath,
		"-f", "1",
		"-l", "1",
		"-singlefile",
		"-r", strconv.Itoa(renderDPI),
		"-png",
		pdfPath,
		outputPrefix,
	)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	outputPath := outputPrefix + ".png"

	if err := cmd.Run(); err != nil {
		_ = removeRegularFileOnly(outputPath)
		return "", fmt.Errorf("pdftoppm failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}

	if err := requireRegularFile(outputPath); err != nil {
		_ = removeRegularFileOnly(outputPath)
		return "", fmt.Errorf("rendered PNG invalid: %w", err)
	}

	return outputPath, nil
}

func findPdftoppm() (string, error) {
	rel := filepath.Join(popplerDirName, "Library", "bin", "pdftoppm.exe")

	if wd, err := os.Getwd(); err == nil {
		p := filepath.Join(wd, rel)
		if fileExists(p) {
			return p, nil
		}
	}

	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), rel)
		if fileExists(p) {
			return p, nil
		}
	}

	if p, err := exec.LookPath("pdftoppm.exe"); err == nil {
		return p, nil
	}

	return "", fmt.Errorf("pdftoppm.exe not found; expected .\\%s", rel)
}

func cropTopPNG(inputPath string, height int) (string, error) {
	if err := requireRegularFile(inputPath); err != nil {
		return "", fmt.Errorf("input PNG: %w", err)
	}

	file, err := os.Open(inputPath)
	if err != nil {
		return "", fmt.Errorf("open rendered PNG: %w", err)
	}

	img, err := png.Decode(file)
	_ = file.Close()
	if err != nil {
		return "", fmt.Errorf("decode PNG: %w", err)
	}

	b := img.Bounds()
	if height > b.Dy() {
		height = b.Dy()
	}
	if height <= 0 {
		return "", errors.New("invalid crop height")
	}

	cropRect := image.Rect(b.Min.X, b.Min.Y, b.Max.X, b.Min.Y+height)
	dst := image.NewRGBA(image.Rect(0, 0, cropRect.Dx(), cropRect.Dy()))
	draw.Draw(dst, dst.Bounds(), img, cropRect.Min, draw.Src)

	outputPath := fmt.Sprintf("%s-top-%d.png", strings.TrimSuffix(inputPath, filepath.Ext(inputPath)), height)
	out, err := os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", fmt.Errorf("create crop PNG: %w", err)
	}

	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(out, dst); err != nil {
		_ = out.Close()
		_ = removeRegularFileOnly(outputPath)
		return "", fmt.Errorf("encode crop PNG: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = removeRegularFileOnly(outputPath)
		return "", err
	}

	return outputPath, nil
}

func OCRSpace(imagePath string) (string, string, error) {
	if ocrAPIKey == "" || ocrAPIKey == "CHANGE_ME" {
		return "", "", errors.New("OCR API key is not configured")
	}

	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		text, ms, retryable, err := ocrSpaceOnce(imagePath, ocrAPIKey)
		if err == nil {
			return text, ms, nil
		}
		lastErr = err
		if !retryable || attempt == 3 {
			break
		}
		time.Sleep(time.Duration(attempt*2) * time.Second)
	}
	return "", "", lastErr
}

func ocrSpaceOnce(imagePath, apiKey string) (string, string, bool, error) {
	file, err := os.Open(imagePath)
	if err != nil {
		return "", "", false, err
	}
	defer file.Close()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("file", filepath.Base(imagePath))
	if err != nil {
		return "", "", false, err
	}
	if _, err := io.Copy(part, file); err != nil {
		return "", "", false, err
	}

	_ = writer.WriteField("language", "eng")
	_ = writer.WriteField("isOverlayRequired", "false")
	_ = writer.WriteField("OCREngine", "2")

	if err := writer.Close(); err != nil {
		return "", "", false, err
	}

	req, err := http.NewRequest(http.MethodPost, apiURL, &body)
	if err != nil {
		return "", "", false, err
	}

	req.Header.Set("apikey", apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("User-Agent", "Josi-XCR-check/GUI")

	client := &http.Client{Timeout: 30 * time.Second}

	resp, err := client.Do(req)
	if err != nil {
		return "", "", true, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", true, err
	}

	if resp.StatusCode != http.StatusOK {
		retryable := resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode >= 500

		return "", "", retryable, fmt.Errorf("OCR API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var result OCRResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", "", false, err
	}

	if result.IsErroredOnProcessing {
		return "", result.ProcessingTimeInMilliseconds, true,
			fmt.Errorf("OCR failed: %s %s", strings.Join(result.ErrorMessage, "; "), result.ErrorDetails)
	}

	if len(result.ParsedResults) == 0 {
		return "", result.ProcessingTimeInMilliseconds, true, errors.New("no OCR result")
	}

	parsed := result.ParsedResults[0]
	if parsed.ErrorMessage != "" {
		return "", result.ProcessingTimeInMilliseconds, true, errors.New(parsed.ErrorMessage)
	}

	return parsed.ParsedText, result.ProcessingTimeInMilliseconds, false, nil
}

func extractFields(text string) XCRResult {
	result := XCRResult{RawText: text}

	if match := xcrRegex.FindStringSubmatch(text); len(match) >= 2 {
		result.XCR = "XCR" + match[1]
	}
	if match := arriveRegex.FindStringSubmatch(text); len(match) >= 2 {
		result.ArriveDate = match[1]
	}

	return result
}

func resolveMonthDir(root string, t time.Time) (string, error) {
	wantNormalized := normalizeMonthFolder(fmt.Sprintf("%s - %d", t.Format("January"), t.Year()))

	entries, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}

	for _, e := range entries {
		if e.IsDir() && normalizeMonthFolder(e.Name()) == wantNormalized {
			return filepath.Join(root, e.Name()), nil
		}
	}

	dir := filepath.Join(root, fmt.Sprintf("%s - %d", t.Format("January"), t.Year()))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return dir, nil
}

func normalizeMonthFolder(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.ReplaceAll(s, "–", "-")
	s = strings.ReplaceAll(s, "—", "-")
	s = monthSpaceRegex.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, " - ", "-")
	s = strings.ReplaceAll(s, " -", "-")
	s = strings.ReplaceAll(s, "- ", "-")
	return s
}

func moveFile(src, dst string) error {
	// Refuse directories and symlinks before any destructive file operation.
	if err := requireRegularPDF(src); err != nil {
		return fmt.Errorf("unsafe source refused: %w", err)
	}

	if st, err := os.Lstat(dst); err == nil {
		if st.IsDir() {
			return fmt.Errorf("destination is a directory; refusing: %s", dst)
		}
		return fmt.Errorf("destination already exists; refusing: %s", dst)
	} else if !os.IsNotExist(err) {
		return err
	}

	// Always copy first with O_EXCL, flush and verify, then remove ONLY the
	// exact source file. We intentionally do not use os.Rename here, so the
	// destination can never be replaced by rename semantics.
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file: %s", src)
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}

	copyOK := false
	defer func() {
		_ = out.Close()
		if !copyOK {
			_ = removeRegularFileOnly(dst)
		}
	}()

	written, err := io.Copy(out, in)
	if err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		_ = in.Close()
		return err
	}
	// Windows will refuse to remove a file while this process still has it
	// open. Close the source explicitly before the guarded delete.
	if err := in.Close(); err != nil {
		return fmt.Errorf("close source before cleanup: %w", err)
	}

	if written != info.Size() {
		return fmt.Errorf("copy size mismatch: source=%d copied=%d", info.Size(), written)
	}

	dstInfo, err := os.Stat(dst)
	if err != nil {
		return fmt.Errorf("verify destination: %w", err)
	}
	if !dstInfo.Mode().IsRegular() || dstInfo.Size() != info.Size() {
		return errors.New("destination verification failed")
	}

	copyOK = true

	if err := removeRegularFileOnly(src); err != nil {
		return fmt.Errorf("destination copied, but source was not removed: %w", err)
	}

	return nil
}

func sameFileSHA256(a, b string) (bool, error) {
	if err := requireRegularFile(a); err != nil {
		return false, fmt.Errorf("source verify: %w", err)
	}
	if err := requireRegularFile(b); err != nil {
		return false, fmt.Errorf("destination verify: %w", err)
	}

	ha, err := sha256File(a)
	if err != nil {
		return false, err
	}
	hb, err := sha256File(b)
	if err != nil {
		return false, err
	}
	return ha == hb, nil
}

func sha256File(path string) ([32]byte, error) {
	var zero [32]byte
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()
		return zero, err
	}
	if err := f.Close(); err != nil {
		return zero, err
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func writeCSVReport(root string, results []ProcessResult) (string, error) {
	if len(results) == 0 {
		return "", nil
	}

	path := filepath.Join(root, "xcr-run-"+time.Now().Format("20060102-150405.000000000")+".csv")

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return "", err
	}
	defer f.Close()

	w := csv.NewWriter(f)
	defer w.Flush()

	_ = w.Write([]string{
		"source", "xcr", "arrive_date", "status",
		"destination", "error", "elapsed_seconds", "ocr_milliseconds",
	})

	for _, r := range results {
		_ = w.Write([]string{
			r.Source,
			r.XCR,
			r.ArriveDate,
			r.Status,
			r.Destination,
			r.Error,
			fmt.Sprintf("%.3f", r.Elapsed.Seconds()),
			r.OCRMillis,
		})
	}

	w.Flush()
	return path, w.Error()
}

func buildXCRIndex(root string) (map[string]string, error) {
	index := make(map[string]string)

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(d.Name()), ".pdf") {
			return nil
		}

		if xcr := xcrFilenameRegex.FindString(d.Name()); xcr != "" {
			index[strings.ToUpper(xcr)] = path
		}
		return nil
	})

	return index, err
}

func uniqueXCRsFromText(text string) []string {
	seen := make(map[string]bool)
	var out []string

	for _, x := range xcrFilenameRegex.FindAllString(text, -1) {
		x = strings.ToUpper(x)
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(filepath.Clean(a))
	bb, errB := filepath.Abs(filepath.Clean(b))
	if errA != nil || errB != nil {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return strings.EqualFold(aa, bb)
}

func sameOrInside(path, root string) bool {
	p, err1 := filepath.Abs(filepath.Clean(path))
	r, err2 := filepath.Abs(filepath.Clean(root))
	if err1 != nil || err2 != nil {
		return false
	}

	rel, err := filepath.Rel(r, p)
	if err != nil {
		return false
	}

	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func requireRegularFile(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("symlink refused: %s", path)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", path)
	}
	return nil
}

func requireRegularPDF(path string) error {
	if !strings.EqualFold(filepath.Ext(path), ".pdf") {
		return fmt.Errorf("not a PDF: %s", path)
	}
	return requireRegularFile(path)
}

// removeRegularFileOnly is the only deletion primitive in the program.
// It refuses empty paths, directories, and symlinks.
func removeRegularFileOnly(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("refusing to delete empty path")
	}

	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to delete symlink: %s", path)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("refusing to delete non-regular file: %s", path)
	}

	return os.Remove(path)
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
