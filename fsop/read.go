package fsop

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
)

// lineOffset scans r from its start and returns the byte offset at which
// line k (counting from 0) begins, and the number of lines before that
// offset. When r has k lines or fewer it returns r's length and its line
// count; a last line without a newline counts as a line. When stop >= 0
// and the scan passes offset stop without reaching line k, it returns
// early with off > stop.
func lineOffset(r io.Reader, k, stop int64) (off, lines int64, err error) {
	if k <= 0 {
		return 0, 0, nil
	}
	buf := make([]byte, 64*1024)
	last := byte('\n')
	for {
		n, rerr := r.Read(buf)
		chunk := buf[:n]
		for len(chunk) > 0 {
			i := bytes.IndexByte(chunk, '\n')
			if i < 0 {
				off += int64(len(chunk))
				last = chunk[len(chunk)-1]
				break
			}
			off += int64(i + 1)
			chunk = chunk[i+1:]
			last = '\n'
			lines++
			if lines == k {
				return off, lines, nil
			}
		}
		if stop >= 0 && off > stop {
			return off, lines, nil
		}
		if errors.Is(rerr, io.EOF) {
			if last != '\n' {
				lines++
			}
			return off, lines, nil
		}
		if rerr != nil {
			return off, lines, rerr
		}
	}
}

func countLines(f *os.File) (int64, error) {
	_, n, err := lineOffset(io.NewSectionReader(f, 0, math.MaxInt64), math.MaxInt64, -1)
	return n, err
}

func offsetOfLine(f *os.File, k int64) (int64, error) {
	off, _, err := lineOffset(io.NewSectionReader(f, 0, math.MaxInt64), k, -1)
	return off, err
}

// segment reads bytes [start, end) of f into a FileContent with the given
// positions, refusing more than limit bytes.
func (r *runner) segment(f *os.File, rel string, start, end, limit int64, unit ContentUnit, pstart, pend int64) (any, error) {
	if end < start {
		end = start
	}
	if end-start > limit {
		return nil, tooLarge(r.op, r.fpath(rel), end-start, limit)
	}
	buf := make([]byte, end-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, r.wrap(rel, err)
	}
	return FileContent{
		Content:       string(buf[:n]),
		ContentType:   unit,
		StartPosition: pstart,
		EndPosition:   pend,
	}, nil
}

// count validates head and tail's bytes and lines: exactly one, not
// negative.
func (r *runner) count(path string, b, l *int64) (int64, ContentUnit, error) {
	switch {
	case (b == nil) == (l == nil):
		return 0, "", errorf(KindInvalid, r.op, path, "exactly one of bytes or lines must be given")
	case b != nil && *b < 0, l != nil && *l < 0:
		return 0, "", errorf(KindInvalid, r.op, path, "bytes and lines must not be negative")
	case b != nil:
		return *b, UnitBytes, nil
	}
	return *l, UnitLines, nil
}

func (r *runner) head(a *HeadRequest) (any, error) {
	n, unit, err := r.count(a.Path, a.Bytes, a.Lines)
	if err != nil {
		return nil, err
	}
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	f, info, err := r.openRegular(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size, limit := info.Size(), r.limits.head()
	if unit == UnitBytes {
		end := min(n, size)
		if a.SkipTrailing {
			end = max(size-n, 0)
		}
		return r.segment(f, rel, 0, end, limit, unit, 0, end)
	}
	if a.SkipTrailing {
		total, err := countLines(f)
		if err != nil {
			return nil, r.wrap(rel, err)
		}
		keep := max(total-n, 0)
		end, err := offsetOfLine(f, keep)
		if err != nil {
			return nil, r.wrap(rel, err)
		}
		return r.segment(f, rel, 0, end, limit, unit, 0, keep)
	}
	end, got, err := lineOffset(io.NewSectionReader(f, 0, math.MaxInt64), n, limit)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	return r.segment(f, rel, 0, end, limit, unit, 0, got)
}

func (r *runner) tail(a *TailRequest) (any, error) {
	n, unit, err := r.count(a.Path, a.Bytes, a.Lines)
	if err != nil {
		return nil, err
	}
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	f, info, err := r.openRegular(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size, limit := info.Size(), r.limits.tail()
	if unit == UnitBytes {
		start := max(size-n, 0)
		if a.SkipHeading {
			start = min(n, size)
		}
		return r.segment(f, rel, start, size, limit, unit, start, size)
	}
	total, err := countLines(f)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	first := max(total-n, 0)
	if a.SkipHeading {
		first = min(n, total)
	}
	start, err := offsetOfLine(f, first)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	return r.segment(f, rel, start, size, limit, unit, first, total)
}

func (r *runner) view(a *ViewRequest) (any, error) {
	if a.Size < 0 || a.Offset < 0 {
		return nil, errorf(KindInvalid, r.op, a.Path, "size and offset must not be negative")
	}
	limit := r.limits.view()
	if a.Size > limit {
		return nil, tooLarge(r.op, a.Path, a.Size, limit)
	}
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	f, info, err := r.openRegular(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size := info.Size()
	start := min(a.Offset, size)
	end := size
	if a.Size > 0 {
		end = min(start+a.Size, size)
	}
	return r.segment(f, rel, start, end, limit, UnitBytes, start, end)
}
