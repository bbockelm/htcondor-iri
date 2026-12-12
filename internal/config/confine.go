package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// mountInfoPath is read for mount points; tests replace it.
var mountInfoPath = "/proc/self/mountinfo"

// confinementWarnings reports what os.Root cannot confine beneath root:
// a /proc beneath it, and other mount points beneath it (bind mounts look
// like ordinary directories to os.Root).
func confinementWarnings(name, root string) []string {
	var out []string
	if root == "/proc" || isBeneath("/proc", root) {
		out = append(out, fmt.Sprintf("IRI_FILESYSTEM_%s_ROOT: %s is inside /proc", name, root))
	}
	if isBeneath(root, "/proc") {
		out = append(out, fmt.Sprintf("IRI_FILESYSTEM_%s_ROOT: /proc is beneath %s; os.Root does not stop /proc paths", name, root))
	}
	for _, mp := range mountPoints() {
		if isBeneath(root, mp) {
			out = append(out, fmt.Sprintf("IRI_FILESYSTEM_%s_ROOT: mount point %s is beneath %s; os.Root does not stop bind mounts", name, mp, root))
		}
	}
	return out
}

// isBeneath reports whether p lies strictly beneath dir.
func isBeneath(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../")
}

// mountPoints lists the mount points in mountinfo, or nothing where the
// file does not exist (not Linux).
func mountPoints() []string {
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// Field 5 is the mount point, with spaces etc. octal-escaped.
		fields := strings.Fields(sc.Text())
		if len(fields) >= 5 {
			out = append(out, unescapeMount(fields[4]))
		}
	}
	return out
}

func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			var v byte
			ok := true
			for _, c := range s[i+1 : i+4] {
				if c < '0' || c > '7' {
					ok = false
					break
				}
				v = v*8 + byte(c-'0')
			}
			if ok {
				b.WriteByte(v)
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
