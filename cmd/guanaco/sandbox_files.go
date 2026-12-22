package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
)

// The file tools work on the workspace from the host. os.Root refuses any path,
// symlinks included, that leads outside it.

func (s *sandbox) openRoot() (*os.Root, error) {
	if err := os.MkdirAll(s.opts.workspace, 0o755); err != nil {
		return nil, fmt.Errorf("workspace %s: %v", s.opts.workspace, err)
	}
	return os.OpenRoot(s.opts.workspace)
}

// openRegular opens an ordinary file in root. A program can leave a named pipe
// in the workspace; O_NONBLOCK keeps opening it from waiting for ever.
func openRegular(root *os.Root, p string, flag int) (*os.File, os.FileInfo, error) {
	f, err := root.OpenFile(p, flag|syscall.O_NONBLOCK, 0o644)
	if err != nil {
		if fi, serr := root.Stat(p); serr == nil && fi.IsDir() {
			return nil, nil, fmt.Errorf("%s is a folder", p)
		}
		// Windows can't follow a link made in the container, and os.Root won't leave the workspace.
		if fi, serr := root.Lstat(p); serr == nil && fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 && !errors.Is(err, os.ErrPermission) {
			return nil, nil, fmt.Errorf("%s is a link the file tools can't follow; use run_command, or the file it points to", p)
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	switch {
	case err != nil:
	case fi.IsDir():
		err = fmt.Errorf("%s is a folder", p)
	case !fi.Mode().IsRegular():
		err = fmt.Errorf("%s is not an ordinary file", p)
	default:
		return f, fi, nil
	}
	f.Close()
	return nil, nil, err
}

// writeFileInRoot replaces p in one step. A symlink (inside root) is written
// through instead, so that it stays a link.
func writeFileInRoot(root *os.Root, p string, data []byte, perm os.FileMode) error {
	lfi, err := root.Lstat(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	exists := err == nil
	if exists {
		if lfi.IsDir() {
			return fmt.Errorf("%s is a folder", p)
		}
		link := lfi.Mode()&os.ModeSymlink != 0
		flag := os.O_WRONLY
		if link {
			flag |= os.O_CREATE
		}
		// Also refuses a read-only file, which replacing would get around.
		f, _, err := openRegular(root, p, flag)
		if err != nil {
			return err
		}
		if link {
			err = f.Truncate(0)
			if err == nil {
				_, err = f.Write(data)
			}
			return errors.Join(err, f.Close())
		}
		f.Close()
		perm = lfi.Mode().Perm()
	}
	tmp := path.Join(path.Dir(p), ".guanaco-tmp-"+randID())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = errors.Join(err, f.Close())
	if err == nil && exists {
		err = root.Chmod(tmp, perm) // the umask may have taken bits away
	}
	if err == nil {
		err = root.Rename(tmp, p)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

func (s *sandbox) writeFile(p, content string) (string, error) {
	root, err := s.openRoot()
	if err != nil {
		return "", err
	}
	defer root.Close()
	if dir := path.Dir(p); dir != "." {
		err = root.MkdirAll(dir, 0o755)
	}
	if err == nil {
		err = writeFileInRoot(root, p, []byte(content), 0o644)
	}
	if err != nil {
		return "", fmt.Errorf("couldn't write %s: %v", p, err)
	}
	return fmt.Sprintf("Wrote /work/%s (%d bytes).", p, len(content)), nil
}

func (s *sandbox) editFile(p, oldText, newText string) (string, error) {
	root, err := s.openRoot()
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, fi, err := openRegular(root, p, os.O_RDWR)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("no such file: %s", p)
	case errors.Is(err, os.ErrPermission):
		return "", fmt.Errorf("%s can't be read or is read-only", p)
	case err != nil:
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, sandboxMaxWrite+1))
	f.Close()
	if err != nil {
		return "", err
	}
	if len(data) > sandboxMaxWrite {
		return "", fmt.Errorf("%s is larger than 2 MB; edit it with run_command instead", p)
	}
	switch n := bytes.Count(data, []byte(oldText)); {
	case n == 0:
		return "", fmt.Errorf("old_text not found in %s", p)
	case n > 1:
		return "", fmt.Errorf("old_text matched %d times in %s; include more surrounding context so it matches once", n, p)
	}
	out := bytes.Replace(data, []byte(oldText), []byte(newText), 1)
	if len(out) > sandboxMaxWrite {
		return "", errors.New("edited file would exceed 2 MB limit")
	}
	if err := writeFileInRoot(root, p, out, fi.Mode().Perm()); err != nil {
		return "", err
	}
	return fmt.Sprintf("Edited /work/%s.", p), nil
}

func (s *sandbox) deleteFile(p string) (string, error) {
	root, err := s.openRoot()
	if err != nil {
		return "", err
	}
	defer root.Close()
	if _, err := root.Lstat(p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("no such file or folder: %s", p)
		}
		return "", err
	}
	if err := root.RemoveAll(p); err != nil {
		return "", err
	}
	return fmt.Sprintf("Deleted /work/%s.", p), nil
}

func discardLine(br *bufio.Reader) error {
	for {
		if _, err := br.ReadSlice('\n'); !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
}

// readFile returns count lines (0: all) from line from, as far as they fit.
func (s *sandbox) readFile(p string, from, count int) (string, error) {
	root, err := s.openRoot()
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, _, err := openRegular(root, p, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no such file: %s", p)
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	start := max(from, 1)
	for line := 1; line < start; line++ {
		if err := discardLine(br); errors.Is(err, io.EOF) {
			return "", nil
		} else if err != nil {
			return "", err
		}
	}
	var buf bytes.Buffer
	for lines := 0; (count == 0 || lines < count) && buf.Len() <= sandboxMaxRead; {
		chunk, err := br.ReadSlice('\n')
		buf.Write(chunk[:min(len(chunk), sandboxMaxRead+1-buf.Len())])
		if err == nil {
			lines++
		} else if errors.Is(err, io.EOF) {
			break
		} else if !errors.Is(err, bufio.ErrBufferFull) {
			return "", err
		}
	}
	data := buf.String()
	if strings.ContainsRune(data, 0) {
		return fmt.Sprintf("/work/%s is a binary file; it can't be shown as text.", p), nil
	}
	if len(data) <= sandboxMaxRead {
		return data, nil
	}
	shown := cutUTF8(data, sandboxMaxRead)
	end := strings.LastIndexByte(shown, '\n')
	if end < 0 {
		return shown + fmt.Sprintf("\n[line %d is cut at %d KB; use run_command]", start, sandboxMaxRead>>10), nil
	}
	shown = shown[:end+1]
	return shown + fmt.Sprintf("[the file continues: read on with start_line %d]", start+strings.Count(shown, "\n")), nil
}

func (s *sandbox) listFiles(p string) (string, error) {
	root, err := s.openRoot()
	if err != nil {
		return "", err
	}
	defer root.Close()
	if fi, err := root.Stat(p); errors.Is(err, os.ErrNotExist) || err == nil && !fi.IsDir() {
		return "", fmt.Errorf("no such folder: %s", p)
	} else if err != nil {
		return "", err
	}
	const maxEntries = 400
	var sb strings.Builder
	count := 0
	var walk func(dir, rel string, depth int) error
	walk = func(dir, rel string, depth int) error {
		f, err := root.OpenFile(dir, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		entries, err := f.ReadDir(-1)
		f.Close()
		if err != nil {
			return err
		}
		slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if count++; count > maxEntries {
				return nil
			}
			shown := path.Join(rel, e.Name())
			if e.IsDir() { // false for a symlink, so links are not followed
				fmt.Fprintf(&sb, "%s/\n", shown)
				if depth < 3 {
					_ = walk(path.Join(dir, e.Name()), shown, depth+1) // one that can't be read is only named
				}
				continue
			}
			var size int64
			if info, err := e.Info(); err == nil {
				size = info.Size()
			}
			fmt.Fprintf(&sb, "%s  (%d bytes)\n", shown, size)
		}
		return nil
	}
	if err := walk(p, "", 1); err != nil {
		return "", err
	}
	if sb.Len() == 0 {
		return "The folder is empty.", nil
	}
	if count > maxEntries {
		fmt.Fprintf(&sb, "... (truncated at %d entries)\n", maxEntries)
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}
