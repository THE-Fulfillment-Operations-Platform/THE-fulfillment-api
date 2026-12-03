package routes

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"the-fulfillment/backend/internal/models"
)

// streamUpload gửi một file `size` byte qua multipart mà không dựng cả thân
// request trong RAM (ghi theo luồng qua pipe), như trình duyệt tải file lớn.
func (h *chatHTTP) streamUpload(t *testing.T, path string, role models.Role, name string, size int64) *httptest.ResponseRecorder {
	t.Helper()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		fw, err := mw.CreateFormFile("file", name)
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		chunk := make([]byte, 1<<20)
		for i := range chunk {
			chunk[i] = byte('a' + i%26)
		}
		for left := size; left > 0; {
			n := int64(len(chunk))
			if left < n {
				n = left
			}
			if _, err := fw.Write(chunk[:n]); err != nil {
				pw.CloseWithError(err)
				return
			}
			left -= n
		}
		pw.CloseWithError(mw.Close())
	}()
	req := httptest.NewRequest(http.MethodPost, path, pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+h.tokens[role])
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	_ = pr.Close() // handler dừng đọc sớm (413) thì gỡ goroutine ghi
	return w
}

// File chat 100 MB (mặc định mới, anh Kiên 03/12): đúng 100 MB qua được cả trần
// thân request chung MAX_BODY_MB=32 lẫn handler, và được đọc theo luồng (không
// nạp cả file vào RAM); lố 1 byte thì 413. Các route khác vẫn giữ trần 32 MB.
func TestChatHTTP_BigUpload(t *testing.T) {
	if testing.Short() {
		t.Skip("ghi 2 × 100 MB ra đĩa tạm")
	}
	const max = 100 << 20
	h := newChatHTTP(t, max) // cfg.MaxBodyBytes = 32 MB như production
	w := h.json(http.MethodPost, "/api/chat/conversations", models.RoleOps, map[string]interface{}{"user_id": h.ids[models.RoleQC]})
	if w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("mở cuộc = %d %s", w.Code, w.Body.String())
	}
	var conv struct {
		ID uint `json:"id"`
	}
	decode(t, w, &conv)
	path := "/api/chat/conversations/" + uitoa(conv.ID) + "/files"

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	w = h.streamUpload(t, path, models.RoleOps, "file-thiet-ke-100MB.zip", max)
	runtime.ReadMemStats(&after)
	if w.Code != http.StatusCreated {
		t.Fatalf("file đúng 100 MB = %d %s", w.Code, w.Body.String())
	}
	var att struct {
		Size int64 `json:"size"`
	}
	decode(t, w, &att)
	if att.Size != max {
		t.Fatalf("cỡ ghi nhận %d, want %d", att.Size, max)
	}
	// Đọc theo luồng: cả lượt tải 100 MB cấp phát chưa tới 40 MB (nạp cả file
	// vào RAM như trước sẽ vượt 100 MB).
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 40<<20 {
		t.Fatalf("tải 100 MB cấp phát %d MB RAM — file đang bị nạp cả vào bộ nhớ", alloc>>20)
	}

	w = h.streamUpload(t, path, models.RoleOps, "lo-1-byte.zip", max+1)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "FILE_TOO_LARGE") {
		t.Fatalf("file 100 MB + 1 byte = %d %s", w.Code, w.Body.String())
	}

	// Route khác: vẫn trần chung 32 MB (khai Content-Length 33 MB là bị chặn ngay).
	req := httptest.NewRequest(http.MethodPost, "/api/chat/groups", strings.NewReader("{}"))
	req.ContentLength = 33 << 20
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.tokens[models.RoleOps])
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("route khác nhận thân 33 MB = %d, want 413 (trần MAX_BODY_MB)", rec.Code)
	}
}

// Mạng xưởng chậm: máy chủ thật có ReadTimeout (production 5 phút), nhưng tải
// file chat được nới hạn đọc riêng — một lượt tải kéo dài hơn ReadTimeout vẫn
// xong, không bị cắt giữa chừng.
func TestChatHTTP_SlowUploadOutlivesReadTimeout(t *testing.T) {
	h := newChatHTTP(t, 1<<20)
	w := h.json(http.MethodPost, "/api/chat/conversations", models.RoleOps, map[string]interface{}{"user_id": h.ids[models.RoleQC]})
	var conv struct {
		ID uint `json:"id"`
	}
	decode(t, w, &conv)

	srv := httptest.NewUnstartedServer(h.router)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		fw, _ := mw.CreateFormFile("file", "cham.zip")
		for i := 0; i < 6; i++ { // ~900 ms, gấp 3 ReadTimeout
			if _, err := fw.Write(bytes.Repeat([]byte{'x'}, 4096)); err != nil {
				pw.CloseWithError(err)
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
		pw.CloseWithError(mw.Close())
	}()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/chat/conversations/"+uitoa(conv.ID)+"/files", pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+h.tokens[models.RoleOps])
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("tải chậm bị cắt: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("tải chậm = %d %s", resp.StatusCode, body)
	}
}
