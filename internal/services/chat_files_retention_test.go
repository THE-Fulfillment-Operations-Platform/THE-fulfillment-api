package services

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"the-fulfillment/backend/internal/chatfiles"
	"the-fulfillment/backend/internal/models"
)

// File chat lớn hơn + tự xoá sau 4 ngày (anh Kiên 03/12: "phần gửi file dung
// lượng tăng lên và có thể tự xoá file sau 4 ngày để đỡ nặng").

// Giới hạn cỡ: file đúng bằng giới hạn được nhận (và nằm nguyên vẹn trong kho),
// lố 1 byte bị chặn 413. Đường tải theo luồng (UploadFileFrom từ file tạm) cũng vậy.
func TestChatFiles_SizeLimitEdge(t *testing.T) {
	v := newV2Fixture(t)
	s := v.svc
	c, _ := s.OpenDirect(v.ktv1, v.ktv2.ID)

	const limit = 256 << 10
	s.opts.FileMaxBytes = limit
	exact := bytes.Repeat([]byte{'z'}, limit)
	a, err := s.UploadFile(v.ktv1, c.ID, "sat-gioi-han.zip", exact)
	if err != nil {
		t.Fatalf("file đúng bằng giới hạn phải được nhận: %v", err)
	}
	stored, _ := s.repo.Chat.AttachmentByID(a.ID)
	if b, _ := os.ReadFile(filepath.Join(v.dir, stored.StorageKey)); !bytes.Equal(b, exact) || stored.Size != limit {
		t.Fatalf("file trong kho sai (%d byte, ghi %d)", len(b), stored.Size)
	}
	_, err = s.UploadFile(v.ktv1, c.ID, "lo-1-byte.zip", append(exact, 'z'))
	wantChatStatus(t, err, http.StatusRequestEntityTooLarge, "file lố giới hạn 1 byte")

	// Theo luồng từ file tạm (đường handler thật dùng).
	tmp, err := os.CreateTemp(t.TempDir(), "up-*")
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	if _, err := tmp.Write(exact); err != nil {
		t.Fatal(err)
	}
	_, _ = tmp.Seek(0, 0)
	b, err := s.UploadFileFrom(v.ktv1, c.ID, "tu-file-tam.zip", tmp, limit)
	if err != nil || b.Size != limit {
		t.Fatalf("tải theo luồng: %v %+v", err, b)
	}
	_, err = s.UploadFileFrom(v.ktv1, c.ID, "lo.zip", tmp, limit+1)
	wantChatStatus(t, err, http.StatusRequestEntityTooLarge, "luồng lố giới hạn")

	// Mặc định mới: 100 MB (khi không cấu hình).
	if got := NewChatService(s.repo, nil, ChatOptions{}).FileMaxBytes(); got != 100<<20 {
		t.Fatalf("mặc định FileMaxBytes = %d, want 100 MB", got)
	}
}

// failingDeletes: kho đĩa thật nhưng n lần Delete đầu tiên lỗi (mất mạng tới
// Supabase, ổ lỗi…).
type failingDeletes struct {
	chatfiles.Store
	n int
}

func (f *failingDeletes) Delete(ctx context.Context, key string) error {
	if f.n > 0 {
		f.n--
		return errors.New("kho tạm lỗi")
	}
	return f.Store.Delete(ctx, key)
}

func setMessageAge(t *testing.T, v *v2Fixture, msgID uint, age time.Duration) {
	t.Helper()
	if err := v.db.Model(&models.ChatMessage{}).Where("id = ?", msgID).
		Update("created_at", time.Now().Add(-age)).Error; err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Tự xoá file đã gửi quá 4 ngày: file gốc + ảnh nhỏ bị xoá khỏi kho, dòng đính
// kèm được đánh dấu (tin nhắn giữ nguyên, web thấy expired, không còn URL), file
// 3 ngày còn nguyên, file chưa gửi không đụng, file ngoài chat không đụng; xoá
// lỗi thì lần sau thử lại; RETENTION=0 thì không xoá gì.
func TestChatFiles_RetentionSweep(t *testing.T) {
	v := newV2Fixture(t)
	s := v.svc
	s.opts.FileRetention = 4 * 24 * time.Hour
	c, _ := s.OpenDirect(v.ktv1, v.ktv2.ID)

	if cfg, _ := s.Config(v.ktv1); cfg.FileRetentionDays != 4 {
		t.Fatalf("config.file_retention_days = %d, want 4", cfg.FileRetentionDays)
	}

	// Tin cũ 5 ngày: một ảnh lớn (có ảnh nhỏ) + một PDF.
	bigImg := chatPNG(t, chatThumbPx+200, 40)
	oldImg, err := s.UploadFile(v.ktv1, c.ID, "mau cu.png", bigImg)
	if err != nil {
		t.Fatal(err)
	}
	oldPDF, err := s.UploadFile(v.ktv1, c.ID, "bao gia cu.pdf", []byte("%PDF-1.4\n%%EOF"))
	if err != nil {
		t.Fatal(err)
	}
	oldMsg, err := s.SendMessage(v.ktv1, c.ID, SendInput{Body: "file cũ", AttachmentIDs: []uint{oldImg.ID, oldPDF.ID}})
	if err != nil {
		t.Fatal(err)
	}
	// Tin 3 ngày: còn trong hạn.
	fresh, _ := s.UploadFile(v.ktv1, c.ID, "moi.zip", []byte("PK mới"))
	freshMsg, err := s.SendMessage(v.ktv1, c.ID, SendInput{AttachmentIDs: []uint{fresh.ID}})
	if err != nil {
		t.Fatal(err)
	}
	// File tải lên mà chưa gửi: việc của dọn file mồ côi, không phải của hạn giữ.
	orphan, _ := s.UploadFile(v.ktv1, c.ID, "chua gui.txt", []byte("nháp"))
	setMessageAge(t, v, oldMsg.ID, 5*24*time.Hour)
	setMessageAge(t, v, freshMsg.ID, 3*24*time.Hour)

	rowOf := func(id uint) *models.ChatAttachment {
		t.Helper()
		r, err := s.repo.Chat.AttachmentByID(id)
		if err != nil {
			t.Fatalf("dòng đính kèm %d mất: %v", id, err)
		}
		return r
	}
	oImg, oPDF, fr, or := rowOf(oldImg.ID), rowOf(oldPDF.ID), rowOf(fresh.ID), rowOf(orphan.ID)
	if oImg.ThumbKey == "" {
		t.Fatal("ảnh lớn phải có ảnh nhỏ để kiểm cả ảnh nhỏ bị xoá")
	}
	inStore := func(key string) string { return filepath.Join(v.dir, key) }

	// File KHÔNG phải của chat: cache ảnh mockup / file thiết kế / label ở thư
	// mục khác, và một file lạ nằm ngay trong thư mục chat mà không có dòng đính
	// kèm. Quét hết hạn không được đụng.
	outside := t.TempDir()
	notChat := []string{
		filepath.Join(outside, "thumbs", "mockup.jpg"),
		filepath.Join(outside, "design", "batch-101558.pdf"),
		filepath.Join(outside, "labels", "label.pdf"),
		inStore("c999/2026-11/khong-phai-dinh-kem.bin"),
	}
	for _, p := range notChat {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Cũ hẳn 30 ngày cho chắc là không xoá theo tuổi file.
		old := time.Now().Add(-30 * 24 * time.Hour)
		_ = os.Chtimes(p, old, old)
	}
	oldURL := parseFileURL(t, oldImg.URL)

	// Lần 1: kho lỗi khi xoá → không đánh dấu gì, lần sau thử lại.
	disk := s.opts.Files
	s.opts.Files = &failingDeletes{Store: disk, n: 100}
	if n := s.SweepExpiredFiles(); n != 0 {
		t.Fatalf("kho lỗi mà vẫn báo xoá %d file", n)
	}
	if rowOf(oldImg.ID).ExpiredAt != nil || rowOf(oldPDF.ID).ExpiredAt != nil {
		t.Fatal("xoá lỗi mà vẫn đánh dấu hết hạn — lần sau sẽ không thử lại")
	}
	s.opts.Files = disk

	// Lần 2: kho bình thường → xoá đúng 2 file cũ.
	if n := s.SweepExpiredFiles(); n != 2 {
		t.Fatalf("xoá %d file, want 2 (ảnh + PDF của tin 5 ngày)", n)
	}
	for _, k := range []string{oImg.StorageKey, oImg.ThumbKey, oPDF.StorageKey} {
		if exists(inStore(k)) {
			t.Fatalf("file hết hạn %s vẫn còn trong kho", k)
		}
	}
	for _, id := range []uint{oldImg.ID, oldPDF.ID} {
		if r := rowOf(id); r.ExpiredAt == nil {
			t.Fatalf("dòng đính kèm %d chưa được đánh dấu hết hạn", id)
		}
	}
	// Còn nguyên: file 3 ngày, file chưa gửi, mọi file không phải chat.
	for _, k := range []string{fr.StorageKey, or.StorageKey} {
		if !exists(inStore(k)) {
			t.Fatalf("file %s chưa tới hạn mà bị xoá", k)
		}
	}
	if rowOf(fresh.ID).ExpiredAt != nil || rowOf(orphan.ID).ExpiredAt != nil {
		t.Fatal("file chưa tới hạn bị đánh dấu hết hạn")
	}
	for _, p := range notChat {
		if !exists(p) {
			t.Fatalf("quét hết hạn đụng vào file không phải đính kèm chat: %s", p)
		}
	}

	// Tin nhắn giữ nguyên; đính kèm hiện "đã tự xoá", không còn URL; URL cũ hết mở được.
	var got *ChatMessageDTO
	for _, m := range messagesOf(t, s, v.ktv2, c.ID) {
		if m.ID == oldMsg.ID {
			mm := m
			got = &mm
		}
	}
	if got == nil || got.Body != "file cũ" || len(got.Attachments) != 2 {
		t.Fatalf("tin cũ phải còn nguyên chữ + 2 đính kèm: %+v", got)
	}
	for _, a := range got.Attachments {
		if !a.Expired || a.URL != "" || a.DownloadURL != "" || a.ThumbURL != "" || a.Name == "" || a.Size == 0 {
			t.Fatalf("đính kèm hết hạn = %+v", a)
		}
	}
	if _, err := s.OpenFile(oldURL["id"], oldURL["v"], oldURL["e"], oldURL["s"], false); err == nil {
		t.Fatal("URL ký của file đã tự xoá vẫn mở được")
	}

	// Chạy lại: không còn gì để xoá.
	if n := s.SweepExpiredFiles(); n != 0 {
		t.Fatalf("quét lại xoá thêm %d file", n)
	}

	// RETENTION_DAYS=0: tắt hẳn — file gửi 10 ngày trước vẫn giữ.
	s.opts.FileRetention = 0
	setMessageAge(t, v, freshMsg.ID, 10*24*time.Hour)
	if n := s.SweepExpiredFiles(); n != 0 || !exists(inStore(fr.StorageKey)) || rowOf(fresh.ID).ExpiredAt != nil {
		t.Fatalf("RETENTION=0 mà vẫn xoá (%d)", n)
	}
	if cfg, _ := s.Config(v.ktv1); cfg.FileRetentionDays != 0 {
		t.Fatalf("config.file_retention_days = %d, want 0 khi tắt", cfg.FileRetentionDays)
	}
	// Bật lại thì file 10 ngày đi luôn.
	s.opts.FileRetention = 4 * 24 * time.Hour
	if n := s.SweepExpiredFiles(); n != 1 || exists(inStore(fr.StorageKey)) {
		t.Fatalf("bật lại hạn giữ: xoá %d file", n)
	}
}
