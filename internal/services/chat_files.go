package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"the-fulfillment/backend/internal/apperr"
	"the-fulfillment/backend/internal/chatfiles"
	"the-fulfillment/backend/internal/models"
)

// Gửi ảnh và file trong chat (#5453). Luồng: trình duyệt tải từng file lên
// (POST /chat/conversations/:id/files) → nhận id → gửi tin kèm attachment_ids.
// File nằm trong kho (đĩa server hoặc Supabase Storage, xem chatfiles); trình
// duyệt xem/tải qua URL ký HMAC có hạn (/api/chat/files/:id?…), kho Supabase thì
// URL đó chuyển tiếp sang signed URL của Supabase.

// chatFileKinds: đuôi file được nhận → nhóm. "image"/"pdf" xem được ngay trong
// trình duyệt (sau khi kiểm nội dung thật đúng loại); còn lại chỉ tải về.
var chatFileKinds = map[string]string{
	".jpg": "image", ".jpeg": "image", ".png": "image", ".gif": "image", ".webp": "image",
	".pdf": "pdf",
	".doc": "file", ".docx": "file", ".xls": "file", ".xlsx": "file", ".csv": "file", ".txt": "file",
	".ppt": "file", ".pptx": "file", ".zip": "file", ".rar": "file", ".7z": "file",
	".ai": "file", ".psd": "file", ".cdr": "file", ".dxf": "file", ".svg": "file", ".eps": "file",
	".heic": "file", ".mp4": "file", ".mov": "file",
}

// chatImageMimes: kiểu ảnh trình duyệt hiện trực tiếp (kiểm bằng nội dung, không tin đuôi).
var chatImageMimes = map[string]bool{"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true}

func isImageMime(m string) bool { return chatImageMimes[m] }

// chatThumbPx: ảnh lớn hơn thì dựng thêm bản nhỏ cho khung chat.
const chatThumbPx = 1280

var errChatFileSig = errors.New("invalid chat file request")

// FilesEnabled: có kho file không.
func (s *ChatService) FilesEnabled() bool { return s.opts.Files != nil }

// FileMaxBytes: cỡ tối đa một file.
func (s *ChatService) FileMaxBytes() int64 { return s.opts.FileMaxBytes }

func cleanFileName(name string) string {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' || r == '"' {
			return -1
		}
		return r
	}, name)
	if name == "." || name == "" {
		name = "file"
	}
	return truncateRunes(name, 180)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// FileRetentionDays: số ngày giữ file đã gửi; 0 = giữ mãi.
func (s *ChatService) FileRetentionDays() int {
	return int(s.opts.FileRetention / (24 * time.Hour))
}

// chatThumbSrcMax: ảnh nặng hơn thì không dựng ảnh nhỏ (phải nạp cả ảnh vào RAM
// để giải mã) — khung chat dùng thẳng ảnh gốc.
const chatThumbSrcMax = 40 << 20

// CanUpload: kiểm quyền gửi file vào cuộc TRƯỚC khi nhận thân file, để người
// không được gửi không đẩy được cả trăm MB lên máy chủ.
func (s *ChatService) CanUpload(a Actor, convID uint) error {
	if _, _, err := s.requireMember(a, convID); err != nil {
		return err
	}
	if s.opts.Files == nil {
		return apperr.Forbidden("Chưa bật gửi file trong chat")
	}
	return nil
}

// FileTooLarge: lỗi 413 chuẩn của chat (handler cũng dùng khi cắt luồng tải lên).
func (s *ChatService) FileTooLarge() error {
	return apperr.New(http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE",
		fmt.Sprintf("File quá %d MB", s.opts.FileMaxBytes>>20))
}

// UploadFile nhận một file đã nằm trong RAM (file nhỏ, test).
func (s *ChatService) UploadFile(a Actor, convID uint, filename string, data []byte) (*ChatAttachmentDTO, error) {
	return s.UploadFileFrom(a, convID, filename, bytes.NewReader(data), int64(len(data)))
}

// UploadFileFrom nhận một file cho cuộc convID (chưa gắn vào tin nào). src đọc
// lại được từ đầu (handler đưa file tạm trên đĩa), size là số byte của nó: file
// được chép thẳng sang kho, không nạp cả file vào RAM (trừ ảnh ≤ 40 MB, cần giải
// mã để dựng ảnh nhỏ).
func (s *ChatService) UploadFileFrom(a Actor, convID uint, filename string, src io.ReadSeeker, size int64) (*ChatAttachmentDTO, error) {
	if err := s.CanUpload(a, convID); err != nil {
		return nil, err
	}
	if size > s.opts.FileMaxBytes {
		return nil, s.FileTooLarge()
	}
	if size <= 0 {
		return nil, apperr.BadRequest("File rỗng")
	}
	name := cleanFileName(filename)
	ext := strings.ToLower(filepath.Ext(name))
	kind, ok := chatFileKinds[ext]
	if !ok {
		return nil, apperr.New(http.StatusUnsupportedMediaType, "FILE_TYPE",
			"Loại file này không gửi được trong chat (nhận ảnh, PDF, Word/Excel/PowerPoint, file nén, file thiết kế)")
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(src, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, apperr.BadRequest("Không đọc được file")
	}
	sniffed := http.DetectContentType(head[:n])
	if i := strings.IndexByte(sniffed, ';'); i >= 0 {
		sniffed = sniffed[:i]
	}
	mimeType := mime.TypeByExtension(ext)
	if i := strings.IndexByte(mimeType, ';'); i >= 0 {
		mimeType = mimeType[:i]
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	switch kind {
	case "image":
		if !chatImageMimes[sniffed] {
			return nil, apperr.New(http.StatusUnsupportedMediaType, "FILE_TYPE", "File không phải ảnh thật (đuôi "+ext+")")
		}
		mimeType = sniffed
	case "pdf":
		if sniffed != "application/pdf" {
			return nil, apperr.New(http.StatusUnsupportedMediaType, "FILE_TYPE", "File không phải PDF thật")
		}
		mimeType = "application/pdf"
	}
	if free := s.opts.Files.FreeBytes(); free >= 0 && free-size < s.opts.MinFreeBytes {
		chatLog("từ chối file: ổ đĩa còn %d MB", free>>20)
		return nil, apperr.New(http.StatusInsufficientStorage, "STORAGE_FULL",
			"Ổ đĩa máy chủ sắp đầy, chưa nhận file được — báo kỹ thuật")
	}

	now := s.now()
	base := fmt.Sprintf("c%d/%s/%s", convID, now.Format("2006-01"), randHex(12))
	att := &models.ChatAttachment{
		ConversationID: convID, UploaderID: a.ID, StorageKey: base + ext,
		Name: name, Mime: mimeType, Size: size,
	}
	// File 100 MB lên Supabase cần cả phút; kho đĩa thì vài giây.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rewind := func() error {
		_, err := src.Seek(0, io.SeekStart)
		return err
	}
	if kind == "image" {
		if err := rewind(); err != nil {
			return nil, apperr.BadRequest("Không đọc được file")
		}
		if cfg, _, err := image.DecodeConfig(src); err == nil {
			att.Width, att.Height = cfg.Width, cfg.Height
		}
		// Ảnh lớn: thêm bản JPEG nhỏ cho khung chat (GIF giữ nguyên để còn động).
		big := att.Width > chatThumbPx || att.Height > chatThumbPx || size > 600<<10
		if mimeType != "image/gif" && big && size <= chatThumbSrcMax && rewind() == nil {
			if data, err := io.ReadAll(io.LimitReader(src, size)); err == nil {
				if thumb, err := shrinkToJPEG(data, chatThumbPx); err == nil {
					if err := s.opts.Files.Put(ctx, base+".thumb.jpg", bytes.NewReader(thumb), int64(len(thumb)), "image/jpeg"); err == nil {
						att.ThumbKey = base + ".thumb.jpg"
					}
				}
			}
		}
	}
	if err := rewind(); err != nil {
		return nil, apperr.BadRequest("Không đọc được file")
	}
	if err := s.opts.Files.Put(ctx, att.StorageKey, src, size, mimeType); err != nil {
		chatLog("lưu file lỗi (%s): %v", s.opts.Files.Kind(), err)
		if att.ThumbKey != "" {
			_ = s.opts.Files.Delete(ctx, att.ThumbKey)
		}
		return nil, apperr.Internal("Không lưu được file, thử lại sau")
	}
	if err := s.repo.Chat.CreateAttachment(att); err != nil {
		_ = s.opts.Files.Delete(ctx, att.StorageKey)
		if att.ThumbKey != "" {
			_ = s.opts.Files.Delete(ctx, att.ThumbKey)
		}
		return nil, apperr.Internal("could not save file").Wrap(err)
	}
	d := s.attachmentDTO(*att)
	return &d, nil
}

// ---------- URL ký ----------

func (s *ChatService) fileSig(id uint, variant string, exp int64) string {
	mac := hmac.New(sha256.New, s.opts.FileSecret)
	fmt.Fprintf(mac, "%d|%s|%d", id, variant, exp)
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// fileURL: URL ký có hạn. Hạn làm tròn lên mốc giờ để URL đứng yên trong một
// giờ — trình duyệt dùng lại ảnh đã tải thay vì tải lại mỗi lần làm mới danh sách.
func (s *ChatService) fileURL(id uint, variant string, download bool) string {
	exp := s.now().Add(s.opts.FileURLTTL).Truncate(time.Hour).Add(time.Hour).Unix()
	u := fmt.Sprintf("/api/chat/files/%d?v=%s&e=%d&s=%s", id, variant, exp, s.fileSig(id, variant, exp))
	if download {
		u += "&dl=1"
	}
	return u
}

func (s *ChatService) attachmentDTO(a models.ChatAttachment) ChatAttachmentDTO {
	if a.ExpiredAt != nil {
		// Đã tự xoá khỏi kho: còn tên + cỡ, không phát URL nào (bấm vào chỉ ra 404).
		return ChatAttachmentDTO{
			ID: a.ID, Name: a.Name, Mime: a.Mime, Size: a.Size, IsImage: isImageMime(a.Mime),
			Width: a.Width, Height: a.Height, Expired: true,
		}
	}
	d := ChatAttachmentDTO{
		ID: a.ID, Name: a.Name, Mime: a.Mime, Size: a.Size, IsImage: isImageMime(a.Mime),
		Width: a.Width, Height: a.Height,
		URL: s.fileURL(a.ID, "full", false), DownloadURL: s.fileURL(a.ID, "full", true),
	}
	if d.IsImage {
		if a.ThumbKey != "" {
			d.ThumbURL = s.fileURL(a.ID, "thumb", false)
		} else {
			d.ThumbURL = d.URL
		}
	}
	return d
}

// ChatFileServe: cách handler phát một file.
type ChatFileServe struct {
	LocalPath string
	Redirect  string
	Mime      string
	Name      string
	Inline    bool
	ETag      string
}

// OpenFile kiểm URL ký rồi cho biết phát file nào. Mọi lỗi là cùng một lỗi mờ
// (endpoint không cần đăng nhập, không giải thích cho người dò).
func (s *ChatService) OpenFile(idParam, variant, expParam, sig string, download bool) (*ChatFileServe, error) {
	if s.opts.Files == nil {
		return nil, errChatFileSig
	}
	id64, err := strconv.ParseUint(idParam, 10, 64)
	if err != nil || id64 == 0 || (variant != "full" && variant != "thumb") {
		return nil, errChatFileSig
	}
	exp, err := strconv.ParseInt(expParam, 10, 64)
	if err != nil || s.now().Unix() > exp {
		return nil, errChatFileSig
	}
	if !hmac.Equal([]byte(s.fileSig(uint(id64), variant, exp)), []byte(sig)) {
		return nil, errChatFileSig
	}
	att, err := s.repo.Chat.AttachmentByID(uint(id64))
	if err != nil || att.ExpiredAt != nil {
		return nil, errChatFileSig
	}
	key, mimeType := att.StorageKey, att.Mime
	if variant == "thumb" && att.ThumbKey != "" {
		key, mimeType = att.ThumbKey, "image/jpeg"
	}
	inline := !download && (isImageMime(mimeType) || mimeType == "application/pdf")
	dlName := ""
	if !inline {
		dlName = att.Name
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	path, redirect, err := s.opts.Files.Locate(ctx, key, time.Hour, dlName)
	if err != nil {
		if !errors.Is(err, chatfiles.ErrNotFound) {
			chatLog("mở file %d lỗi: %v", att.ID, err)
		}
		return nil, errChatFileSig
	}
	return &ChatFileServe{
		LocalPath: path, Redirect: redirect, Mime: mimeType, Name: att.Name, Inline: inline,
		ETag: fmt.Sprintf(`"cf%d-%s"`, att.ID, variant),
	}, nil
}

// ---------- dọn file ----------

func (s *ChatService) deleteStored(ctx context.Context, a models.ChatAttachment) {
	if s.opts.Files == nil {
		return
	}
	if err := s.opts.Files.Delete(ctx, a.StorageKey); err != nil {
		chatLog("xoá file %d lỗi: %v", a.ID, err)
	}
	if a.ThumbKey != "" {
		_ = s.opts.Files.Delete(ctx, a.ThumbKey)
	}
}

// SweepOrphanFiles xoá file tải lên mà không gửi trong 24 giờ.
func (s *ChatService) SweepOrphanFiles() int {
	rows, err := s.repo.Chat.OrphanAttachments(s.now().Add(-24*time.Hour), 500)
	if err != nil {
		chatLog("dọn file lỗi: %v", err)
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	n := 0
	for _, a := range rows {
		s.deleteStored(ctx, a)
		if s.repo.Chat.DeleteAttachment(a.ID) == nil {
			n++
		}
	}
	if n > 0 {
		chatLog("đã dọn %d file tải lên mà không gửi", n)
	}
	return n
}

// chatExpireBatch: số dòng mỗi trang khi quét file hết hạn.
const chatExpireBatch = 200

// chatRetentionStart: MỐC bật tính năng tự xoá trên production — 03/12/2026
// 19:00 giờ VN. Coi như hằng số (Go không có hằng time.Time); không đổi theo env.
//
// Đồng hồ giữ file của file gửi TRƯỚC mốc chạy từ mốc chứ không từ lúc gửi: hạn
// xoá = max(lúc gửi, mốc) + hạn giữ. Lý do: xoá là không hoàn tác, nên lúc vừa
// deploy KHÔNG được xoá ngay hàng loạt file chat cũ (gửi từ 17/11) — file cũ được
// giữ thêm đủ hạn giữ (4 ngày) kể từ mốc để xưởng kịp tải về (home 03/12).
// File gửi sau mốc theo đúng luật N ngày kể từ lúc gửi.
var chatRetentionStart = time.Date(2026, 12, 3, 19, 0, 0, 0, time.FixedZone("ICT", 7*60*60))

// SweepExpiredFiles xoá khỏi kho các file chat đã gửi quá FileRetention (anh Kiên
// 03/12: "tự xoá file sau 4 ngày để đỡ nặng") rồi đánh dấu expired_at. Tin nhắn
// giữ nguyên; web hiện "File đã tự xoá sau N ngày". Hạn tính từ max(lúc gửi,
// chatRetentionStart). Chỉ xoá khoá ghi trong bảng chat_attachments (file gốc +
// ảnh nhỏ của chính nó) trong kho chat — không bao giờ đụng file thiết kế, file
// sản xuất của batch, cache ảnh mockup hay label. Xoá lỗi thì ghi log và để
// nguyên dòng: lần quét sau (mỗi giờ) thử lại. Trả về số file đã xoá.
func (s *ChatService) SweepExpiredFiles() int {
	if s.opts.Files == nil || s.opts.FileRetention <= 0 {
		return 0
	}
	// Xoá khi max(lúc gửi, mốc) + hạn giữ < now, tức lúc gửi < before VÀ mốc <
	// before. Mốc chưa qua đủ hạn giữ thì chưa file nào tới hạn.
	before := s.now().Add(-s.opts.FileRetention)
	if !chatRetentionStart.Before(before) {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	done, failed := 0, 0
	var after uint
	for ctx.Err() == nil {
		rows, err := s.repo.Chat.ExpiringAttachments(before, after, chatExpireBatch)
		if err != nil {
			chatLog("quét file hết hạn lỗi: %v", err)
			break
		}
		for _, a := range rows {
			after = a.ID
			if err := s.opts.Files.Delete(ctx, a.StorageKey); err != nil {
				failed++
				chatLog("xoá file hết hạn %d lỗi (thử lại lần sau): %v", a.ID, err)
				continue
			}
			if a.ThumbKey != "" {
				if err := s.opts.Files.Delete(ctx, a.ThumbKey); err != nil {
					failed++
					chatLog("xoá ảnh nhỏ của file hết hạn %d lỗi (thử lại lần sau): %v", a.ID, err)
					continue
				}
			}
			if err := s.repo.Chat.MarkAttachmentExpired(a.ID, s.now()); err != nil {
				failed++
				chatLog("đánh dấu file hết hạn %d lỗi (thử lại lần sau): %v", a.ID, err)
				continue
			}
			done++
		}
		if len(rows) < chatExpireBatch {
			break
		}
	}
	switch {
	case failed > 0:
		chatLog("đã tự xoá %d file gửi quá %d ngày, %d file lỗi (thử lại lần sau)", done, s.FileRetentionDays(), failed)
	case done > 0:
		chatLog("đã tự xoá %d file gửi quá %d ngày", done, s.FileRetentionDays())
	}
	return done
}

// janitorRun: một lượt dọn. Lỗi bất ngờ (panic) chỉ ghi log, không làm sập API.
func (s *ChatService) janitorRun() {
	defer func() {
		if r := recover(); r != nil {
			chatLog("dọn file chat panic: %v", r)
		}
	}()
	s.SweepOrphanFiles()
	s.SweepExpiredFiles()
}

// StartJanitor dọn file chat tới khi ctx xong: file tải lên mà không gửi (quá
// 24 giờ) và file đã gửi quá hạn giữ. Chạy một lượt 5 phút sau khi khởi động
// (deploy nhiều lần trong ngày không làm lỡ lượt), rồi mỗi giờ.
func (s *ChatService) StartJanitor(ctx context.Context) {
	if s.opts.Files == nil {
		return
	}
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
			s.janitorRun()
		}
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.janitorRun()
			}
		}
	}()
}
