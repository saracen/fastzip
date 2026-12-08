//go:build unix

package fastzip

import (
	"io"
	"os"
	"syscall"

	"github.com/klauspost/compress/zip"
	"github.com/saracen/fastzip/internal/extrafield"
)

func (a *Archiver) createHeader(fi os.FileInfo, hdr *zip.FileHeader) (io.Writer, error) {
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if ok {
		hdr.Extra = extrafield.AppendUnixN(hdr.Extra, stat.Uid, stat.Gid)
	}

	return a.zw.CreateHeader(hdr)
}

func (a *Archiver) createRaw(fi os.FileInfo, hdr *zip.FileHeader) (io.Writer, error) {
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if ok {
		hdr.Extra = extrafield.AppendUnixN(hdr.Extra, stat.Uid, stat.Gid)
	}

	return a.zw.CreateRaw(hdr)
}
