package replica

import (
	"encoding/binary"
	"io"
	"os"
)

// maxInline은 쓰기 한 번에서 페이지로 실어 보내는 최대 크기다. 넘으면 DB 파일을 통째로 보낸다.
const maxInline = 8 << 20

// Tx is what one write changed: the pages it wrote and the database size afterwards.
type Tx struct {
	PageSize int
	DBPages  uint32            // 쓰기가 끝난 뒤 DB의 페이지 수
	Pages    map[uint32][]byte // 페이지 번호 → 내용. Whole이면 비어 있다
	Whole    bool              // 바뀐 양이 많아 파일을 통째로 보내야 한다
}

// ReadWAL reads the committed changes out of SQLite's write-ahead log.
// 연결을 닫으면 SQLite가 이 파일의 내용을 DB 파일로 옮기고 지우므로, 닫기 전에 읽어야 한다.
// 쓰기가 없었으면 nil을 돌려준다.
func ReadWAL(path string) (*Tx, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var hdr [32]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, nil // 비어 있다
	}
	if magic := binary.BigEndian.Uint32(hdr[0:]); magic != 0x377f0682 && magic != 0x377f0683 {
		return nil, nil
	}
	pageSize := int(binary.BigEndian.Uint32(hdr[8:]))
	if pageSize < 512 || pageSize > 65536 {
		return nil, nil
	}
	salt := string(hdr[16:24])

	tx := &Tx{PageSize: pageSize, Pages: map[uint32][]byte{}}
	pending := map[uint32][]byte{} // 아직 커밋되지 않은 페이지
	var size int
	committed := false
	var fh [24]byte
	for {
		if _, err := io.ReadFull(f, fh[:]); err != nil {
			break
		}
		if string(fh[8:16]) != salt { // 이전 로그의 찌꺼기
			break
		}
		page := make([]byte, pageSize)
		if _, err := io.ReadFull(f, page); err != nil {
			break
		}
		pending[binary.BigEndian.Uint32(fh[0:])] = page
		if after := binary.BigEndian.Uint32(fh[4:]); after != 0 { // 커밋을 끝내는 프레임
			committed, tx.DBPages = true, after
			for n, p := range pending {
				if _, had := tx.Pages[n]; !had {
					size += pageSize
				}
				tx.Pages[n] = p
			}
			clear(pending)
		}
		if size > maxInline || len(pending)*pageSize > maxInline {
			tx.Whole = true
			tx.Pages, pending = map[uint32][]byte{}, map[uint32][]byte{}
			size = 0
		}
	}
	if !committed {
		return nil, nil
	}
	if tx.Whole {
		tx.Pages = nil
	}
	return tx, nil
}
