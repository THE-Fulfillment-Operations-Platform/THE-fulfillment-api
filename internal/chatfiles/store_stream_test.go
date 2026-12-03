package chatfiles

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Kho đĩa ghi theo luồng: đủ byte thì có file; luồng hụt (client đứt giữa
// chừng) thì báo lỗi và không để lại file cụt hay file .part.
func TestDisk_PutStream(t *testing.T) {
	dir := t.TempDir()
	d, err := NewDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	data := bytes.Repeat([]byte("0123456789"), 100_000) // 1 MB
	if err := d.Put(ctx, "c1/big.zip", io.MultiReader(bytes.NewReader(data)), int64(len(data)), ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "c1/big.zip")); !bytes.Equal(b, data) {
		t.Fatal("nội dung ghi theo luồng sai")
	}
	if err := d.Put(ctx, "c1/cut.zip", bytes.NewReader(data[:10]), int64(len(data)), ""); err == nil {
		t.Fatal("luồng hụt byte phải báo lỗi")
	}
	for _, p := range []string{"c1/cut.zip", "c1/cut.zip.part"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Fatalf("còn sót %s sau lần ghi hỏng", p)
		}
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := d.Put(cctx, "c1/huy.zip", bytes.NewReader(data), int64(len(data)), ""); err == nil {
		t.Fatal("ctx đã huỷ mà vẫn ghi")
	}
}

// Kho Supabase: tải lên theo luồng có Content-Length (không chunked); bucket có
// sẵn với giới hạn cũ 20 MB thì được nâng lên cỡ mới, giới hạn đủ rồi thì thôi.
func TestSupabase_StreamAndRaiseLimit(t *testing.T) {
	var mu sync.Mutex
	limit := `20971520`
	var updates []map[string]interface{}
	var gotLen int64
	var gotTE []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/storage/v1/bucket/chat":
			_, _ = io.WriteString(w, `{"id":"chat","name":"chat","public":false,"file_size_limit":`+limit+`}`)
		case r.Method == "PUT" && r.URL.Path == "/storage/v1/bucket/chat":
			var u map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&u)
			updates = append(updates, u)
			_, _ = io.WriteString(w, `{"message":"Successfully updated"}`)
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/storage/v1/object/chat/"):
			gotLen, gotTE = r.ContentLength, r.TransferEncoding
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	s := NewSupabase(srv.URL, "sb_secret_test", "chat", 100<<20)
	body := strings.Repeat("x", 3000)
	// io.MultiReader: net/http không tự biết cỡ — phải lấy từ tham số size.
	if err := s.Put(ctx, "c1/a.zip", io.MultiReader(strings.NewReader(body)), int64(len(body)), "application/zip"); err != nil {
		t.Fatal(err)
	}
	if gotLen != int64(len(body)) || len(gotTE) != 0 {
		t.Fatalf("tải lên phải có Content-Length %d, nhận %d %v", len(body), gotLen, gotTE)
	}
	if len(updates) != 1 || updates[0]["file_size_limit"] != float64(100<<20) || updates[0]["public"] != false {
		t.Fatalf("bucket 20 MB phải được nâng lên 100 MB, giữ private: %v", updates)
	}

	// Bucket đã đủ lớn (hoặc không đặt giới hạn riêng): không gọi cập nhật.
	for _, l := range []string{`209715200`, `null`} {
		limit = l
		s2 := NewSupabase(srv.URL, "sb_secret_test", "chat", 100<<20)
		if err := s2.EnsureBucket(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(updates) != 1 {
		t.Fatalf("bucket đủ lớn mà vẫn cập nhật: %v", updates)
	}
}
