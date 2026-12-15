package cli

// cp.go — `socker cp` between host and container rootfs (tar stream modes
// included).

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"socker/internal/store"
)

func CmdCp(argv []string) error {
	a, err := parse(argv, spec{
		"a": {kindBool}, "archive": {kindBool},
		"L": {kindBool}, "follow-link": {kindBool},
		"q": {kindBool}, "quiet": {kindBool},
	}, "cp")
	if err != nil {
		return err
	}
	if len(a.rest) != 2 {
		return fmt.Errorf("socker: 'socker cp' requires exactly 2 arguments: socker cp SRC DST\n(container paths look like NAME:/path)")
	}
	src, dst := a.rest[0], a.rest[1]

	srcCont, srcPath := splitContPath(src)
	dstCont, dstPath := splitContPath(dst)

	switch {
	case srcCont != "" && dstCont == "":
		return cpFromContainer(srcCont, srcPath, dst, a.Bool("q"))
	case srcCont == "" && dstCont != "":
		return cpToContainer(src, dstCont, dstPath, a.Bool("q"))
	case srcCont != "" && dstCont != "":
		// container->container via temp dir
		tmp, err := os.MkdirTemp("", "socker-cp-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if err := cpFromContainer(srcCont, srcPath, tmp, true); err != nil {
			return err
		}
		return cpToContainer(tmp, dstCont, dstPath, a.Bool("q"))
	default:
		// host->host passthrough
		if src == "-" {
			return fmt.Errorf("socker: cannot read stdin without a container argument")
		}
		return copyPathSimple(src, dst)
	}
}

func splitContPath(s string) (string, string) {
	i := strings.Index(s, ":")
	if i <= 0 {
		return "", ""
	}
	name := s[:i]
	path := s[i+1:]
	if path == "" {
		path = "/"
	}
	// Windows drive letters are irrelevant on linux VPS; accept only container names
	if strings.Contains(name, "/") {
		return "", ""
	}
	return name, path
}

func cpFromContainer(cid, srcPath, dst string, quiet bool) error {
	c, err := store.LoadContainer(cid)
	if err != nil {
		return err
	}
	rootfs := store.ContRootfs(c.ID)
	full, err := resolveRootfsPath(rootfs, srcPath)
	if err != nil {
		return err
	}
	st, err := os.Stat(full)
	if err != nil {
		return fmt.Errorf("socker: cannot stat %s in container %s: %v", srcPath, cid, err)
	}
	if dst == "-" {
		// tar stream to stdout
		zw := gzip.NewWriter(os.Stdout)
		tw := tar.NewWriter(zw)
		if err := appendToTar(tw, rootfs, full, st); err != nil {
			return err
		}
		tw.Close()
		zw.Close()
		return nil
	}
	// destination: dir or file
	dstSt, dstErr := os.Stat(dst)
	if dstErr == nil && dstSt.IsDir() {
		return copyOneToDir(full, dst, st)
	}
	if st.IsDir() {
		return copyTree(full, dst)
	}
	in, err := os.Open(full)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode()&0777)
	if err != nil {
		return err
	}
	defer out.Close()
	io.Copy(out, in)
	if !quiet {
		fmt.Fprintf(os.Stderr, "copied %s:%s -> %s\n", cid, srcPath, dst)
	}
	return nil
}

func cpToContainer(src, cid, dstPath string, quiet bool) error {
	c, err := store.LoadContainer(cid)
	if err != nil {
		return err
	}
	rootfs := store.ContRootfs(c.ID)
	full, err := resolveRootfsPath(rootfs, dstPath)
	if err != nil {
		return err
	}
	if src == "-" {
		// tar stream from stdin
		zr, err := gzip.NewReader(os.Stdin)
		if err != nil {
			return fmt.Errorf("socker: expected gzip tar on stdin: %v", err)
		}
		tr := tar.NewReader(zr)
		return extractTar(tr, rootfs)
	}
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return copyTree(src, full)
	}
	// if dst is existing dir, copy into it
	if dstSt, err := os.Stat(full); err == nil && dstSt.IsDir() {
		return copyOneToDir(src, full, st)
	}
	os.MkdirAll(filepath.Dir(full), 0755)
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode()&0777)
	if err != nil {
		return err
	}
	defer out.Close()
	io.Copy(out, in)
	if !quiet {
		fmt.Fprintf(os.Stderr, "copied %s -> %s:%s\n", src, cid, dstPath)
	}
	return nil
}

// resolveRootfsPath cleans a container path and rejects proot bind escapes.
func resolveRootfsPath(rootfs, p string) (string, error) {
	clean := filepath.Clean("/" + p)
	if clean == "/" {
		return rootfs, nil
	}
	target := filepath.Join(rootfs, clean)
	rel, err := filepath.Rel(rootfs, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("socker: path %s escapes the container rootfs", p)
	}
	return target, nil
}

func copyOneToDir(src, dstDir string, fi os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(dstDir, filepath.Base(src)), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode()&0777)
	if err != nil {
		return err
	}
	defer out.Close()
	io.Copy(out, in)
	return nil
}

func copyPathSimple(src, dst string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if dstSt, err := os.Stat(dst); err == nil && dstSt.IsDir() && !st.IsDir() {
		return copyOneToDir(src, dst, st)
	}
	if st.IsDir() {
		return copyTree(src, dst)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode()&0777)
	if err != nil {
		return err
	}
	defer out.Close()
	io.Copy(out, in)
	return nil
}

// appendToTar writes the file/dir at full (inside rootfs) into tw.
func appendToTar(tw *tar.Writer, rootfs, full string, fi os.FileInfo) error {
	rel, _ := filepath.Rel(rootfs, full)
	return tarTree(tw, rootfs, full, filepath.ToSlash(rel), fi)
}

func tarTree(tw *tar.Writer, rootfs, p, name string, fi os.FileInfo) error {
	if fi.IsDir() {
		hdr, _ := tar.FileInfoHeader(fi, "")
		hdr.Name = strings.TrimSuffix(name, "/") + "/"
		tw.WriteHeader(hdr)
		entries, _ := os.ReadDir(p)
		for _, e := range entries {
			child := filepath.Join(p, e.Name())
			cfi, err := os.Lstat(child)
			if err != nil {
				continue
			}
			tarTree(tw, rootfs, child, name+"/"+e.Name(), cfi)
		}
		return nil
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		link, _ := os.Readlink(p)
		hdr, _ := tar.FileInfoHeader(fi, link)
		hdr.Name = name
		hdr.Linkname = link
		return tw.WriteHeader(hdr)
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	hdr, _ := tar.FileInfoHeader(fi, "")
	hdr.Name = name
	tw.WriteHeader(hdr)
	in, err := os.Open(p)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(tw, in)
	return err
}

func extractTar(tr *tar.Reader, rootfs string) error {
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		clean := strings.TrimPrefix(hdr.Name, "./")
		if clean == "" {
			continue
		}
		target, err := resolveRootfsPath(rootfs, clean)
		if err != nil {
			continue
		}
		if hdr.Typeflag == tar.TypeDir {
			os.MkdirAll(target, os.FileMode(hdr.Mode)&0777)
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		os.MkdirAll(filepath.Dir(target), 0755)
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0777)
		if err != nil {
			return err
		}
		io.Copy(out, tr)
		out.Close()
	}
}
