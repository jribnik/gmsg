package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

// ---- attachments -----------------------------------------------------------------------------------------------

const (
	webMaxMediaBytes  = 64 << 20
	webMaxMediaPerMsg = 20
)

// mediaView describes one attachment of a message. The decryption key and the phone-side media id never leave this
// process: the page asks for /api/media?m=<message id>&i=<index> and the server looks the rest up.
type mediaView struct {
	Kind  string `json:"kind"` // image, video, audio or file
	Mime  string `json:"mime,omitempty"`
	Name  string `json:"name,omitempty"`
	Size  int64  `json:"size,omitempty"`
	W     int64  `json:"w,omitempty"`
	H     int64  `json:"h,omitempty"`
	Thumb bool   `json:"thumb,omitempty"` // the phone has a separate small preview (videos)
	// Full is false while the phone has only a tiny preview of this (MMS) attachment; the page then asks the phone for
	// the full size (/api/fullsize) and the real media arrives as a message update.
	Full bool `json:"full,omitempty"`
}

type mediaRef struct {
	id, thumbID   string
	key, thumbKey []byte
	mime, name    string
	action        string // the message part id GetFullSizeImage needs
	inline        []byte // tiny preview bytes the phone put in the message itself
}

const webMaxInlinePreview = 64 << 10

type mediaStream struct {
	Body io.ReadCloser
	Mime string // what the phone says; the server decides what is safe to serve
	Name string
}

var errNoMedia = errors.New("no such attachment")

type mediaPart struct {
	mc     *gmproto.MediaContent
	action string
}

// mediaParts lists a message's attachments. A part with no media id yet (a not-yet-downloaded MMS) still counts:
// it carries a tiny inline preview and the id arrives later, after a full-size request.
func mediaParts(m *gmproto.Message) []mediaPart {
	var out []mediaPart
	for _, info := range m.GetMessageInfo() {
		mc := info.GetMediaContent()
		if mc == nil || len(out) >= webMaxMediaPerMsg {
			continue
		}
		if mc.GetMediaID() != "" || mc.GetThumbnailMediaID() != "" || len(mc.GetMediaData()) > 0 {
			out = append(out, mediaPart{mc, info.GetActionMessageID()})
		}
	}
	return out
}

func mediaMime(mc *gmproto.MediaContent) string {
	if t := strings.ToLower(strings.TrimSpace(mc.GetMimeType())); t != "" {
		return t
	}
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(mc.GetMediaName()))); t != "" {
		return strings.ToLower(t)
	}
	return "application/octet-stream"
}

func mediaKind(mt string) string {
	switch {
	case strings.HasPrefix(mt, "image/") && mt != "image/svg+xml":
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/"):
		return "audio"
	}
	return "file"
}

func mediaViewsOf(m *gmproto.Message) []mediaView {
	var out []mediaView
	for _, p := range mediaParts(m) {
		mc := p.mc
		mt := mediaMime(mc)
		out = append(out, mediaView{Full: mc.GetMediaID() != "",
			Kind: mediaKind(mt), Mime: mt, Name: cleanName(mc.GetMediaName()), Size: mc.GetSize(),
			W: mc.GetDimensions().GetWidth(), H: mc.GetDimensions().GetHeight(),
			Thumb: (mc.GetThumbnailMediaID() != "" && len(mc.GetThumbnailDecryptionKey()) > 0) || len(mc.GetMediaData()) > 0,
		})
	}
	return out
}

func mediaRefsOf(m *gmproto.Message) []mediaRef {
	var out []mediaRef
	for _, p := range mediaParts(m) {
		mc := p.mc
		var inline []byte
		if d := mc.GetMediaData(); len(d) > 0 && len(d) <= webMaxInlinePreview {
			inline = d
		}
		out = append(out, mediaRef{action: p.action, inline: inline, id: mc.GetMediaID(), key: mc.GetDecryptionKey(), thumbID: mc.GetThumbnailMediaID(),
			thumbKey: mc.GetThumbnailDecryptionKey(), mime: mediaMime(mc), name: mc.GetMediaName()})
	}
	return out
}

// cleanName makes an attachment name safe to display and to put in a header: no path, no control, quote or bidi-format
// characters (U+202E and friends could make "invoice\u202efdp.exe" read as ".pdf"), valid UTF-8, and at most 120 characters
// with the extension kept (a long stem is cut, not the extension).
func cleanName(s string) string {
	s = filepath.Base(strings.ReplaceAll(s, "\\", "/"))
	if s == "." || s == "/" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '"' || r == '/' || r == '\\' || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	const max = 120
	if utf8.RuneCountInString(out) > max {
		ext := filepath.Ext(out)
		if utf8.RuneCountInString(ext) > 16 {
			ext = ""
		}
		stem := []rune(strings.TrimSuffix(out, ext))
		if keep := max - utf8.RuneCountInString(ext); len(stem) > keep && keep > 0 {
			stem = stem[:keep]
		}
		out = string(stem) + ext
	}
	return out
}

var (
	inlineImage = map[string]bool{"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true}
	inlineAV    = map[string]bool{
		"video/mp4": true, "video/webm": true, "video/3gpp": true, "video/quicktime": true,
		"audio/mpeg": true, "audio/mp4": true, "audio/aac": true, "audio/ogg": true, "audio/webm": true,
		"audio/wav": true, "audio/x-wav": true, "audio/amr": true, "audio/3gpp": true, "audio/x-m4a": true,
	}
)

// serveType decides how an attachment is delivered. Images must really be images (sniffed); video and audio are only
// played inline for a known type that is not text/markup; everything else (SVG, HTML, PDF, …) is a plain download.
func serveType(declared string, peek []byte) (ctype string, inline bool) {
	sniffed := http.DetectContentType(peek)
	if inlineImage[sniffed] {
		return sniffed, true
	}
	if inlineAV[declared] && !strings.HasPrefix(sniffed, "text/") && !strings.HasPrefix(sniffed, "image/") {
		return declared, true
	}
	return "application/octet-stream", false
}

func (s *webServer) handleMedia(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("m")
	idx, err := strconv.Atoi(q.Get("i"))
	if !msgIDRe.MatchString(id) || err != nil || idx < 0 || idx >= webMaxMediaPerMsg {
		writeErr(w, http.StatusBadRequest, "bad attachment reference")
		return
	}
	select {
	case s.mediaSem <- struct{}{}:
		defer func() { <-s.mediaSem }()
	case <-r.Context().Done():
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	ms, err := s.be.Media(ctx, id, idx, q.Get("t") == "1")
	if errors.Is(err, errNoMedia) {
		writeErr(w, http.StatusNotFound, "attachment not available (reload the conversation)")
		return
	}
	if err != nil {
		logWebErr("media", err)
		writeErr(w, http.StatusBadGateway, "could not load the attachment from the phone")
		return
	}
	defer ms.Body.Close()
	br := bufio.NewReaderSize(io.LimitReader(ms.Body, webMaxMediaBytes), 4096)
	peek, _ := br.Peek(512)
	ctype, inline := serveType(strings.ToLower(ms.Mime), peek)
	h := w.Header()
	h.Set("Content-Type", ctype)
	if !inline {
		name := cleanName(ms.Name)
		if name == "" {
			name = "attachment"
		}
		h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	}
	_, _ = io.Copy(w, br)
}

// ---- typing ----------------------------------------------------------------------------------------------------

type typingView struct {
	ConversationID string `json:"conversation_id"`
	Who            string `json:"who,omitempty"`
	Typing         bool   `json:"typing"`
}
