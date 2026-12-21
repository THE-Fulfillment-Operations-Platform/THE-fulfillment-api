package services

import (
	"archive/zip"
	"bytes"
	"fmt"
	"time"

	"the-fulfillment/backend/internal/apperr"
)

// BatchesDetailZip: lựa chọn "mỗi batch một file" của nút Xuất Excel (anh Kiên
// 22/12/2026). Mỗi batch là một file "batch-<mã>.xlsx" có nội dung Y HỆT file
// xuất khi chỉ chọn một batch (BatchesDetailXLSX với một id: sheet Tổng hợp +
// sheet #<mã>), rồi gói chung vào "<n> batch.zip".
//
// Vì sao gói zip thay vì cho trình duyệt tải lần lượt từng file: Chrome (cả bản
// Windows) chặn từ file thứ hai trở đi khi một trang tự tải nhiều file liền nhau
// ("Trang này muốn tải xuống nhiều tệp" — người dùng phải bấm Cho phép, bấm Chặn
// một lần là trang bị chặn luôn tới khi vào cài đặt gỡ), nên tải lần lượt hay mất
// file mà không ai biết. Một file zip là một lần tải, Windows mở được sẵn không
// cần cài gì. Chọn đúng một batch thì trả thẳng file .xlsx, không zip.
func (s *BatchService) BatchesDetailZip(actor Actor, ids []uint) ([]byte, string, error) {
	ids, err := cleanBulkIDs(ids)
	if err != nil {
		return nil, "", err
	}
	if len(ids) == 1 {
		return s.BatchesDetailXLSX(actor, ids)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	used := map[string]int{}
	now := time.Now()
	for _, id := range ids {
		data, name, err := s.BatchesDetailXLSX(actor, []uint{id})
		if err != nil {
			return nil, "", err
		}
		// Hai batch trùng mã (hiếm, mã cũ) không được đè nhau trong zip.
		used[name]++
		if n := used[name]; n > 1 {
			name = fmt.Sprintf("%s (%d).xlsx", name[:len(name)-len(".xlsx")], n)
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: now})
		if err != nil {
			return nil, "", apperr.Internal("could not build zip").Wrap(err)
		}
		if _, err := w.Write(data); err != nil {
			return nil, "", apperr.Internal("could not build zip").Wrap(err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, "", apperr.Internal("could not build zip").Wrap(err)
	}
	return buf.Bytes(), fmt.Sprintf("%d batch.zip", len(ids)), nil
}
