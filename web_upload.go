package main

// Sending attachments from the web client. A multipart POST (same token + same-origin rules as every other write) carries
// the destination, an optional caption and up to webMaxFiles files. Every file is checked here before it reaches the
// phone: a small allowlist of types, and the bytes must actually look like what the name and type claim (an HTML page
// renamed .jpg is refused). Nothing is written to disk.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	webMaxFiles                = 10
	webMaxFormBytes            = 64 << 10 // the non-file fields
	webUploadTimeout           = 5 * time.Minute
	webUploadsPerMinute        = 6
	webUploadAttemptsPerMinute = 40
)

// vars so tests can shrink them
var (
	webMaxFileBytes   int64 = 100 << 20 // RCS allows about this much; the phone recompresses for MMS
	webMaxUploadBytes int64 = 110 << 20 // all parts together
)

type uploadFile struct {
	Name string
	Mime string
	Data []byte
}

// uploadTypes is the extension allowlist, with the MIME type each one is sent as.
var uploadTypes = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp",
	".bmp": "image/bmp", ".heic": "image/heic", ".heif": "image/heic",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm", ".3gp": "video/3gpp",
	".3g2": "video/3gpp2", ".mkv": "video/x-matroska",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac", ".amr": "audio/amr", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".wav": "audio/wav",
	".pdf": "application/pdf", ".txt": "text/plain", ".vcf": "text/vcard", ".ics": "text/calendar",
	".doc": "application/msword", ".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".ppt": "application/vnd.ms-powerpoint", ".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".xls": "application/vnd.ms-excel", ".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".zip": "application/zip",
}

var errUploadType = errors.New("that file type cannot be sent")

// checkUpload decides the MIME type for a file or says why it is refused. The name's extension picks the type; the
// content sniffed from the bytes must be compatible with it.
func checkUpload(name string, data []byte) (uploadFile, error) {
	name = cleanName(name)
	if name == "" {
		name = "attachment"
	}
	if len(data) == 0 {
		return uploadFile{}, errors.New("empty file")
	}
	ext := strings.ToLower(filepath.Ext(name))
	want, ok := uploadTypes[ext]
	if !ok {
		return uploadFile{}, errUploadType
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	got := http.DetectContentType(head)
	if i := strings.IndexByte(got, ';'); i >= 0 {
		got = got[:i]
	}
	octet := got == "application/octet-stream"
	if octet && !magicOK(ext, data) { // "unknown bytes" is only acceptable for types whose signature we can check ourselves
		octet = false
	}
	cat := want[:strings.IndexByte(want, '/')]
	okType := false
	switch {
	case want == "image/heic":
		okType = octet || strings.HasPrefix(got, "image/") || strings.HasPrefix(got, "video/") // HEIC's ftyp box
	case cat == "image":
		okType = strings.HasPrefix(got, "image/")
	case cat == "video":
		okType = strings.HasPrefix(got, "video/") || octet || got == "application/ogg"
	case cat == "audio":
		okType = strings.HasPrefix(got, "audio/") || strings.HasPrefix(got, "video/") || octet || got == "application/ogg"
	case want == "application/pdf":
		okType = got == "application/pdf"
	case strings.HasSuffix(ext, "x") || ext == ".zip":
		okType = got == "application/zip" || octet
	case ext == ".doc" || ext == ".ppt" || ext == ".xls":
		okType = octet
	default: // text/plain, vcard, calendar
		okType = strings.HasPrefix(got, "text/plain") && utf8.Valid(data)
	}
	if !okType {
		return uploadFile{}, fmt.Errorf("%s does not look like a %s file", name, strings.TrimPrefix(ext, "."))
	}
	if strings.EqualFold(name, ext) { // a file named just ".jpg"
		name = "attachment" + ext
	}
	return uploadFile{Name: name, Mime: want, Data: data}, nil
}

func (s *webServer) allowUpload() bool { return s.allow(&s.uploads, webUploadsPerMinute) }

// apiMultipart is api() for the one multipart endpoint: same token and same-origin checks, multipart content type.
func (s *webServer) apiMultipart(next http.HandlerFunc) http.HandlerFunc {
	return s.apiWith("multipart/form-data", next)
}

func (s *webServer) handleSendMedia(w http.ResponseWriter, r *http.Request) {
	// Refuse before reading a byte, and count every attempt (valid or not) against a generous separate budget, so a flood of
	// invalid uploads cannot cost a 110 MB read each. The tighter budget for uploads that validate is charged below.
	if !s.allow(&s.uploadTries, webUploadAttemptsPerMinute) || !s.roomFor(&s.uploads, webUploadsPerMinute) {
		writeErr(w, http.StatusTooManyRequests, "too many uploads, wait a minute")
		return
	}
	select {
	case s.upSem <- struct{}{}:
		defer func() { <-s.upSem }()
	default:
		writeErr(w, http.StatusTooManyRequests, "another upload is still in progress")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, webMaxUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad upload")
		return
	}
	var req sendReq
	var files []uploadFile
	var total int64
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeErr(w, http.StatusRequestEntityTooLarge, "upload too large or malformed")
			return
		}
		switch part.FormName() {
		case "conversation_id", "number", "text":
			b, err := io.ReadAll(io.LimitReader(part, webMaxFormBytes))
			if err != nil {
				writeErr(w, http.StatusBadRequest, "bad upload")
				return
			}
			v := string(b)
			switch part.FormName() {
			case "conversation_id":
				req.ConversationID = v
			case "number":
				req.Number = v
			default:
				req.Text = v
			}
		case "file":
			if len(files) >= webMaxFiles {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("at most %d files per message", webMaxFiles))
				return
			}
			b, err := io.ReadAll(io.LimitReader(part, webMaxFileBytes+1))
			if err != nil {
				writeErr(w, http.StatusRequestEntityTooLarge, "upload too large or malformed")
				return
			}
			if int64(len(b)) > webMaxFileBytes {
				writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("a file is larger than %d MB", webMaxFileBytes>>20))
				return
			}
			total += int64(len(b))
			f, err := checkUpload(part.FileName(), b)
			if err != nil {
				code := http.StatusBadRequest
				if errors.Is(err, errUploadType) {
					code = http.StatusUnsupportedMediaType
				}
				writeErr(w, code, err.Error())
				return
			}
			files = append(files, f)
		default:
			writeErr(w, http.StatusBadRequest, "unexpected form field")
			return
		}
	}
	text := strings.TrimSpace(req.Text)
	switch {
	case len(files) == 0:
		writeErr(w, http.StatusBadRequest, "no files")
		return
	case !utf8.ValidString(text) || utf8.RuneCountInString(text) > webMaxTextRunes:
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("caption must be valid text of at most %d characters", webMaxTextRunes))
		return
	case (req.ConversationID == "") == (req.Number == ""):
		writeErr(w, http.StatusBadRequest, "give exactly one of conversation_id or number")
		return
	case req.ConversationID != "" && !convIDRe.MatchString(req.ConversationID):
		writeErr(w, http.StatusBadRequest, "bad conversation id")
		return
	case req.Number != "" && len(splitNumbers(req.Number)) == 0:
		writeErr(w, http.StatusBadRequest, "bad phone number (digits with an optional leading +; up to 20, comma-separated, for a group)")
		return
	}
	if !s.allowTwo(&s.uploads, webUploadsPerMinute, &s.sends, webSendsPerMinute, len(files)) { // every file is a message: the same budget as text sends
		writeErr(w, http.StatusTooManyRequests, "too many sends, wait a minute")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), webUploadTimeout)
	defer cancel()
	convID, sent, err := s.be.SendMedia(ctx, req.ConversationID, req.Number, text, files)
	if err != nil {
		logWebErr("send-media", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "send failed: " + sendErrText(err), "sent": sent})
		return
	}
	fmt.Fprintf(os.Stderr, "%s sent %d attachment(s) (%d bytes) to conversation %s\n", s.now().Format("15:04:05"), len(files), total, convID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "conversation_id": convID})
}

// magicOK checks the file signature of the types http.DetectContentType cannot identify (it reports them as
// application/octet-stream), so a renamed executable or random bytes is not accepted as a HEIC picture, a Word file or a video.
func magicOK(ext string, b []byte) bool {
	has := func(off int, s string) bool { return len(b) >= off+len(s) && string(b[off:off+len(s)]) == s }
	switch ext {
	case ".heic", ".heif", ".mp4", ".m4v", ".mov", ".3gp", ".3g2", ".m4a": // ISO base media: a "ftyp" box at offset 4
		return has(4, "ftyp")
	case ".mkv", ".webm":
		return has(0, "\x1a\x45\xdf\xa3")
	case ".ogg", ".oga":
		return has(0, "OggS")
	case ".wav":
		return has(0, "RIFF") && has(8, "WAVE")
	case ".mp3":
		return has(0, "ID3") || (len(b) > 1 && b[0] == 0xff && b[1]&0xe0 == 0xe0)
	case ".aac":
		return len(b) > 1 && b[0] == 0xff && b[1]&0xf0 == 0xf0
	case ".amr":
		return has(0, "#!AMR")
	case ".doc", ".ppt", ".xls": // OLE2 compound file
		return has(0, "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")
	case ".docx", ".pptx", ".xlsx", ".zip":
		return has(0, "PK\x03\x04")
	}
	return false
}
