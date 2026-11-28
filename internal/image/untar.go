package image

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// extractLayer 는 레이어 tar 스트림을 dir 에 푼다.
//
// 레이어는 남이 만든 tar 라서 "../../etc/passwd" 같은 경로나 바깥을 가리키는
// 심볼릭 링크가 들어 있을 수 있다. 경로를 하나하나 검사하는 대신, 자기 자신을
// 다시 실행해서 그 자식이 dir 로 chroot 한 뒤에 푼다. chroot 안에서는 무슨 경로를
// 쓰든 dir 밖으로 못 나간다. (docker 의 chrootarchive 와 같은 발상)
func extractLayer(r io.Reader, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	cmd := exec.Command("/proc/self/exe", "untar", dir)
	cmd.Stdin = r
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("레이어 풀기 실패: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// UntarMain 은 `mango untar <dir>` 로 재실행된 자식이다.
func UntarMain(args []string) {
	err := errors.New("사용법: mango untar <dir>")
	if len(args) == 1 {
		if err = syscall.Chroot(args[0]); err == nil {
			if err = os.Chdir("/"); err == nil {
				err = untar(os.Stdin, "/")
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// untar 는 gzip 여부를 알아서 판단해 tar 를 root 밑에 푼다.
// 이미지 레이어의 "삭제 표시"(whiteout)를 overlayfs 가 알아듣는 형태로 바꿔 준다.
//
//	.wh.<이름>      → 아래 레이어의 <이름>을 가린다  → 0:0 문자 장치 파일
//	.wh..wh..opq   → 이 디렉터리의 아래 레이어 내용을 전부 가린다 → trusted.overlay.opaque=y
func untar(in io.Reader, root string) error {
	br := bufio.NewReader(in)
	magic, _ := br.Peek(4)
	var src io.Reader = br
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gz, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer gz.Close()
		src = gz
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		return errors.New("zstd 로 압축된 레이어는 지원하지 않음")
	}

	tr := tar.NewReader(src)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Join(root, filepath.Clean("/"+hdr.Name))
		dir, base := filepath.Split(name)
		dir = filepath.Clean(dir)

		if base == ".wh..wh..opq" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			if err := syscall.Setxattr(dir, "trusted.overlay.opaque", []byte("y"), 0); err != nil {
				return fmt.Errorf("opaque 표시 실패 %s: %w", dir, err)
			}
			continue
		}
		if strings.HasPrefix(base, ".wh.") {
			target := filepath.Join(dir, strings.TrimPrefix(base, ".wh."))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			os.RemoveAll(target)
			if err := syscall.Mknod(target, syscall.S_IFCHR, 0); err != nil {
				return fmt.Errorf("whiteout 생성 실패 %s: %w", target, err)
			}
			continue
		}

		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		mode := uint32(hdr.Mode) & 0o7777
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.Mkdir(name, 0o755); err != nil && !os.IsExist(err) {
				return err
			}
		case tar.TypeReg:
			os.RemoveAll(name)
			f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			os.RemoveAll(name)
			if err := os.Symlink(hdr.Linkname, name); err != nil {
				return err
			}
		case tar.TypeLink:
			os.RemoveAll(name)
			if err := os.Link(filepath.Join(root, filepath.Clean("/"+hdr.Linkname)), name); err != nil {
				return err
			}
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			os.RemoveAll(name)
			kind := uint32(syscall.S_IFIFO)
			if hdr.Typeflag == tar.TypeChar {
				kind = syscall.S_IFCHR
			} else if hdr.Typeflag == tar.TypeBlock {
				kind = syscall.S_IFBLK
			}
			if err := syscall.Mknod(name, kind|mode, int(mkdev(hdr.Devmajor, hdr.Devminor))); err != nil {
				return err
			}
		default:
			continue // PAX 전역 헤더 같은 것들
		}

		if err := os.Lchown(name, hdr.Uid, hdr.Gid); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeSymlink {
			// chown 뒤에 chmod 해야 setuid 비트가 살아남는다.
			if err := syscall.Chmod(name, mode); err != nil {
				return err
			}
			for k, v := range hdr.PAXRecords {
				if attr, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
					_ = syscall.Setxattr(name, attr, []byte(v), 0) // 예: security.capability
				}
			}
		}
	}
	return nil
}

// mkdev 는 major/minor 를 리눅스 dev_t 로 합친다. (glibc 의 makedev 와 같은 비트 배치)
func mkdev(major, minor int64) uint64 {
	ma, mi := uint64(major), uint64(minor)
	return (ma&0xfff)<<8 | (mi & 0xff) | (mi&^0xff)<<12 | (ma&^0xfff)<<32
}
