# Josi XCR Check GUI

## 1. Put Poppler beside the EXE

Expected layout:

Josi-XCR-check/
  Josi-XCR-check.exe
  poppler-26.09.0/
    Library/
      bin/
        pdftoppm.exe
        ...DLLs...

## 2. Set OCR key

Edit in main.go:

    const ocrAPIKey = "CHANGE_ME"

Replace CHANGE_ME with your OCR.space key.

## 3. Build

From PowerShell:

    go mod tidy
    go build -ldflags="-H windowsgui" -o Josi-XCR-check.exe .

The `windowsgui` flag prevents a console window from opening.

## 4. Use

- Select Incoming PDF folder
- Select Archive folder
- Click Start Processing
- The app renders page 1, crops top 310 px, sends it to OCR.space,
  extracts XCR + Arrive date, and archives the PDF.

Check mode:
- Select Archive folder
- Paste XCR numbers
- Click Check XCR List
