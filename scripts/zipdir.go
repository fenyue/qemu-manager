//go:build ignore

// zipdir builds a zip archive whose entry names carry the UTF-8 flag, which
// Info-ZIP on macOS does not set for non-ASCII names such as 部署说明.txt.
// Usage: go run scripts/zipdir.go <source-dir> <output.zip>
package main

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "用法: zipdir <源目录> <输出.zip>")
		os.Exit(2)
	}
	root, out := filepath.Clean(os.Args[1]), os.Args[2]
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		fatal(err)
	}
	f, err := os.Create(out)
	if err != nil {
		fatal(err)
	}
	zw := zip.NewWriter(f)
	walkErr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(filepath.Dir(root), path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		} else {
			hdr.Method = zip.Deflate
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, in)
		closeErr := in.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	zipCloseErr := zw.Close()
	fileCloseErr := f.Close()
	if walkErr != nil {
		removePartial(out)
		fatal(walkErr)
	}
	if zipCloseErr != nil {
		removePartial(out)
		fatal(zipCloseErr)
	}
	if fileCloseErr != nil {
		fatal(fileCloseErr)
	}
}

func removePartial(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "zipdir: 清理不完整的输出失败:", err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "zipdir:", err)
	os.Exit(1)
}
