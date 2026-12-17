package main

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

var (
	jpegBytes = append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, bytes.Repeat([]byte{1}, 64)...)
	pngBytes  = append([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, bytes.Repeat([]byte{2}, 64)...)
	pdfBytes  = []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n")
)

type upPart struct{ field, filename, value string }

func multipartBody(t *testing.T, fields map[string]string, files []upPart) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="`+f.field+`"; filename="`+f.filename+`"`)
		h.Set("Content-Type", "application/octet-stream")
		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(f.value))
	}
	mw.Close()
	return buf.String(), mw.FormDataContentType()
}

func postMedia(t *testing.T, host string, hdr map[string]string, fields map[string]string, files []upPart) (*http.Response, string) {
	body, ct := multipartBody(t, fields, files)
	h := map[string]string{"X-Gmsg-Token": testToken, "Origin": "http://" + host, "Content-Type": ct}
	for k, v := range hdr {
		if v == "" {
			delete(h, k)
		} else {
			h[k] = v
		}
	}
	return do(t, "POST", "http://"+host+"/api/send-media", h, body)
}

func TestSendMediaToConversationWithCaption(t *testing.T) {
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	resp, body := postMedia(t, host, nil, map[string]string{"conversation_id": "c1", "text": " look at this "},
		[]upPart{{"file", "../../etc/pic.JPG", string(jpegBytes)}, {"file", "doc.pdf", string(pdfBytes)}})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if len(be.sentMedia) != 1 {
		t.Fatalf("want one send, got %d", len(be.sentMedia))
	}
	m := be.sentMedia[0]
	if m.Conv != "c1" || m.Text != "look at this" || len(m.Files) != 2 {
		t.Fatalf("unexpected send: %+v", m)
	}
	if m.Files[0].Mime != "image/jpeg" || m.Files[0].Name != "pic.JPG" || m.Files[1].Mime != "application/pdf" {
		t.Fatalf("unexpected files: %+v %+v", m.Files[0].Name, m.Files[1].Mime)
	}
}

func TestSendMediaToNewNumber(t *testing.T) {
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	resp, body := postMedia(t, host, nil, map[string]string{"number": "+14155550100"}, []upPart{{"file", "a.png", string(pngBytes)}})
	if resp.StatusCode != 200 || !strings.Contains(body, "c-new") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if be.sentMedia[0].Number != "+14155550100" || be.sentMedia[0].Conv != "" {
		t.Fatalf("unexpected: %+v", be.sentMedia[0])
	}
}

func TestSendMediaGuards(t *testing.T) {
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	ok := []upPart{{"file", "a.png", string(pngBytes)}}
	cases := []struct {
		name   string
		hdr    map[string]string
		fields map[string]string
		files  []upPart
		want   int
	}{
		{"no token", map[string]string{"X-Gmsg-Token": ""}, map[string]string{"conversation_id": "c1"}, ok, 401},
		{"wrong origin", map[string]string{"Origin": "http://evil.example"}, map[string]string{"conversation_id": "c1"}, ok, 403},
		{"missing origin", map[string]string{"Origin": ""}, map[string]string{"conversation_id": "c1"}, ok, 403},
		{"json content type", map[string]string{"Content-Type": "application/json"}, map[string]string{"conversation_id": "c1"}, ok, 415},
		{"no files", nil, map[string]string{"conversation_id": "c1"}, nil, 400},
		{"both destinations", nil, map[string]string{"conversation_id": "c1", "number": "+1415"}, ok, 400},
		{"neither destination", nil, nil, ok, 400},
		{"bad conversation id", nil, map[string]string{"conversation_id": "../x"}, ok, 400},
		{"bad number", nil, map[string]string{"number": "call me"}, ok, 400},
		{"unknown field", nil, map[string]string{"conversation_id": "c1", "evil": "1"}, ok, 400},
		{"html renamed jpg", nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "x.jpg", "<html><script>alert(1)</script>"}}, 400},
		{"svg", nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "x.svg", "<svg xmlns='http://www.w3.org/2000/svg'/>"}}, 415},
		{"exe", nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "x.exe", "MZ\x90\x00"}}, 415},
		{"no extension", nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "README", "hello"}}, 415},
		{"empty file", nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "a.png", ""}}, 400},
		{"fake pdf", nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "a.pdf", "not a pdf"}}, 400},
	}
	for _, c := range cases {
		resp, body := postMedia(t, host, c.hdr, c.fields, c.files)
		if resp.StatusCode != c.want {
			t.Errorf("%s: want %d, got %d (%s)", c.name, c.want, resp.StatusCode, body)
		}
	}
	if len(be.sentMedia) != 0 {
		t.Fatalf("a refused request reached the phone: %+v", be.sentMedia)
	}
}

func TestSendMediaCapsFilesAndSize(t *testing.T) {
	old := webMaxFileBytes
	webMaxFileBytes = 1000
	defer func() { webMaxFileBytes = old }()
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	big := append([]byte(nil), jpegBytes...)
	big = append(big, bytes.Repeat([]byte{3}, 2000)...)
	if resp, body := postMedia(t, host, nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "big.jpg", string(big)}}); resp.StatusCode != 413 {
		t.Errorf("oversize file: want 413, got %d (%s)", resp.StatusCode, body)
	}
	many := make([]upPart, webMaxFiles+1)
	for i := range many {
		many[i] = upPart{"file", "a.png", string(pngBytes)}
	}
	if resp, body := postMedia(t, host, nil, map[string]string{"conversation_id": "c1"}, many); resp.StatusCode != 400 {
		t.Errorf("too many files: want 400, got %d (%s)", resp.StatusCode, body)
	}
	if len(be.sentMedia) != 0 {
		t.Fatal("refused uploads reached the phone")
	}
}

func TestSendMediaIsRateLimited(t *testing.T) {
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	last := 0
	for i := 0; i < webUploadsPerMinute+2; i++ {
		resp, _ := postMedia(t, host, nil, map[string]string{"conversation_id": "c1"}, []upPart{{"file", "a.png", string(pngBytes)}})
		last = resp.StatusCode
	}
	if last != 429 || len(be.sentMedia) != webUploadsPerMinute {
		t.Fatalf("want 429 after %d sends, last=%d sent=%d", webUploadsPerMinute, last, len(be.sentMedia))
	}
}

func TestSendMediaFailureDoesNotEchoCaption(t *testing.T) {
	be := &fakeBE{err: errors.New("boom secret-caption")}
	_, _, host := testServer(t, be)
	resp, body := postMedia(t, host, nil, map[string]string{"conversation_id": "c1", "text": "private words"}, []upPart{{"file", "a.png", string(pngBytes)}})
	if resp.StatusCode != 502 || strings.Contains(body, "private words") {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
}

func TestCheckUploadTypes(t *testing.T) {
	zip := append([]byte("PK\x03\x04"), bytes.Repeat([]byte{0}, 40)...)
	ok := []struct {
		name, mime string
		data       []byte
	}{
		{"a.jpeg", "image/jpeg", jpegBytes}, {"a.png", "image/png", pngBytes}, {"a.pdf", "application/pdf", pdfBytes},
		{"a.txt", "text/plain", []byte("hello é")}, {"a.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", zip},
		{"a.zip", "application/zip", zip}, {"p.heic", "image/heic", append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c'}, bytes.Repeat([]byte{0}, 20)...)},
		{"a.vcf", "text/vcard", []byte("BEGIN:VCARD\nEND:VCARD\n")},
	}
	for _, c := range ok {
		f, err := checkUpload(c.name, c.data)
		if err != nil || f.Mime != c.mime {
			t.Errorf("%s: want %s, got %q err %v", c.name, c.mime, f.Mime, err)
		}
	}
	bad := []struct {
		name string
		data []byte
	}{
		{"a.png", jpegBytes[:0]}, {"a.png", pdfBytes}, {"a.txt", []byte{0xff, 0xfe, 0x00}}, {"a.docx", []byte("plain text")}, {"a.js", []byte("alert(1)")}, {"a.html", []byte("<html>")},
	}
	for _, c := range bad {
		if _, err := checkUpload(c.name, c.data); err == nil {
			t.Errorf("%s with %q should be refused", c.name, c.data)
		}
	}
}

// ---- regressions from the adversarial review ---------------------------------------------------------------------

func TestCleanNameKeepsTheExtensionOfLongNamesAndStaysValidUTF8(t *testing.T) {
	long := strings.Repeat("a", 130) + ".png"
	if got := cleanName(long); !strings.HasSuffix(got, ".png") || len([]rune(got)) != 120 {
		t.Fatalf("long name: %d runes, %q", len([]rune(got)), got[len(got)-8:])
	}
	multi := strings.Repeat("é", 80) + ".jpg" // 160+ bytes, but only 84 characters
	if got := cleanName(multi); got != multi {
		t.Fatalf("a short name in characters must survive: %q", got)
	}
	cut := cleanName(strings.Repeat("日", 200) + ".pdf")
	if !utf8.ValidString(cut) || !strings.HasSuffix(cut, ".pdf") || len([]rune(cut)) != 120 {
		t.Fatalf("multi-byte cut: valid=%v runes=%d", utf8.ValidString(cut), len([]rune(cut)))
	}
	if _, err := checkUpload(long, pngBytes); err != nil {
		t.Fatalf("a long .png name must still be accepted: %v", err)
	}
}

func TestCleanNameStripsBidiAndControlCharacters(t *testing.T) {
	got := cleanName("invoice\u202efdp.exe\x00\u200b")
	if strings.ContainsAny(got, "\u202e\u200b\x00") {
		t.Fatalf("%q", got)
	}
	if cleanName("../../etc/passwd") != "passwd" || cleanName(`C:\evil\x.txt`) != "x.txt" {
		t.Fatal("path stripping broke")
	}
}

type countingBody struct {
	n    atomic.Int64
	left int
}

func (c *countingBody) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, io.EOF
	}
	k := min(len(p), c.left)
	for i := 0; i < k; i++ {
		p[i] = 'x'
	}
	c.left -= k
	c.n.Add(int64(k))
	return k, nil
}

func TestUploadIsRefusedBeforeTheBodyIsReadWhenTheBudgetIsSpent(t *testing.T) {
	be := &fakeBE{}
	s, _, host := testServer(t, be)
	for i := 0; i < webUploadsPerMinute; i++ { // spend the per-minute upload budget
		if !s.allowUpload() {
			t.Fatal("budget ran out early")
		}
	}
	body := &countingBody{left: 20 << 20}
	req, _ := http.NewRequest("POST", "http://"+host+"/api/send-media", body)
	req.Header.Set("X-Gmsg-Token", testToken)
	req.Header.Set("Origin", "http://"+host)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=zzz")
	req.ContentLength = 20 << 20
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Skipf("server closed the connection early (acceptable): %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("want 429, got %d", resp.StatusCode)
	}
	time.Sleep(200 * time.Millisecond)
	if n := body.n.Load(); n > 4<<20 {
		t.Fatalf("the server consumed %d bytes of a request it was going to refuse", n)
	}
}

func TestEachAttachmentCountsAsASend(t *testing.T) {
	be := &fakeBE{}
	_, _, host := testServer(t, be)
	ten := make([]upPart, 10)
	for i := range ten {
		ten[i] = upPart{"file", "a.png", string(pngBytes)}
	}
	for i, want := range []int{200, 200, 429} { // 10 + 10 files fit the 20-send budget, the third request does not
		resp, body := postMedia(t, host, nil, map[string]string{"conversation_id": "c1"}, ten)
		if resp.StatusCode != want {
			t.Fatalf("request %d: want %d, got %d (%s)", i+1, want, resp.StatusCode, body)
		}
	}
}

func TestPartialAttachmentFailureReportsHowManyWereSent(t *testing.T) {
	be := &fakeBE{err: errors.New("phone said no"), partial: 2}
	_, _, host := testServer(t, be)
	three := []upPart{{"file", "a.png", string(pngBytes)}, {"file", "b.png", string(pngBytes)}, {"file", "c.png", string(pngBytes)}}
	resp, body := postMedia(t, host, nil, map[string]string{"conversation_id": "c1"}, three)
	if resp.StatusCode != 502 || !strings.Contains(body, `"sent":2`) || strings.Contains(body, "phone said no") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}
