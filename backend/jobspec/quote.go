package jobspec

import (
	"regexp"
	"strings"
)

// ArgsV2 renders args as HTCondor's V2 argument string, the value of a
// job's Arguments attribute: each argument in single quotes, a single
// quote inside one doubled. The starter splits it back into exactly args.
func ArgsV2(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = quoteV2(a)
	}
	return strings.Join(parts, " ")
}

// EnvV2 renders env as HTCondor's V2 environment string, the value of a
// job's Environment attribute, with names in sorted order. Names must
// already have passed ValidEnvName.
func EnvV2(names []string, env map[string]string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = n + "=" + quoteV2(env[n])
	}
	return strings.Join(parts, " ")
}

func quoteV2(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// decodeAndRun is a POSIX shell script that replaces each positional
// parameter with its printf %b decoding and runs the result. The x keeps
// trailing newlines from the command substitution.
const decodeAndRun = `for a; do v=$(printf '%bx' "$a"); set -- "$@" "${v%x}"; shift; done; exec "$@"`

// printfEscape writes s for printf %b: backslash, newline and carriage
// return escaped, nothing else.
func printfEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`).Replace(s)
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidEnvName reports whether n can name an environment variable in a
// job's environment.
func ValidEnvName(n string) bool { return envNameRE.MatchString(n) }

// SubmitSafe reports whether s can be written inside a double-quoted
// value of an HTCondor submit file (MY.Attr = "s") and arrive on the job
// ad unchanged.
//
// The submit language cannot carry every string:
//
//   - a newline or other control character ends or corrupts the line;
//   - "$" introduces a macro: $(Cluster) becomes the cluster id, and the
//     $(DOLLAR) escape cannot spell two dollar signs in a row;
//   - a double quote would end the value.
//
// A backslash is an ordinary character in a submit-file string and in
// the old-syntax text the value is sent to the schedd as, including one
// just before the closing quote, which ends the value: "C:\" is C:\.
//
// A string that is not SubmitSafe is set on the job ad after the submit,
// while the job is held (see Submission.Exact).
func SubmitSafe(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '$' || r == '"' {
			return false
		}
	}
	return true
}

// PathSafe reports why path cannot be written as a submit-file command
// value (initialdir = path), or "" when it can. Unlike SubmitSafe values,
// paths go through submit commands that the submit engine itself resolves,
// so a path the language cannot carry is refused rather than set later.
func PathSafe(path string) string {
	for _, r := range path {
		switch {
		case r < 0x20 || r == 0x7f:
			return "contains a control character"
		case r == '$':
			return "contains '$', which the HTCondor submit language reads as a macro"
		case r == '\\':
			// HTCondor splits a path at a backslash in some places
			// (condor_dirname) and not in others (condor_basename), and
			// one ending a submit line continues it.
			return "contains a backslash, which a job's paths cannot carry"
		}
	}
	if strings.TrimSpace(path) != path {
		return "begins or ends with white space"
	}
	return ""
}

// Literal is s as a ClassAd string literal that the schedd reads back as
// exactly s, for a SetAttribute (a job edit). The schedd parses those
// values in the old ClassAd syntax, where a backslash is an ordinary
// character except before a double quote: s is written with each double
// quote as \" and nothing else escaped (see ParseOldString). ok is false
// when s holds a line break, which no value can carry.
func Literal(s string) (lit string, ok bool) {
	if HasLineBreak(s) {
		return "", false
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`, true
}

// HasLineBreak reports whether s holds a newline or carriage return.
func HasLineBreak(s string) bool { return strings.ContainsAny(s, "\n\r") }

// ParseOldString reads lit, a whole SetAttribute value that is a string
// literal, as the schedd's old-syntax lexer does: characters up to a
// double quote; a quote after a backslash is part of the string (the
// backslash dropped) unless it ends the value.
func ParseOldString(lit string) (string, bool) {
	if len(lit) < 2 || lit[0] != '"' {
		return "", false
	}
	src := lit[1:]
	var buf []byte
	i := 0
	for {
		var prev byte
		for i < len(src) && src[i] != '"' {
			prev = src[i]
			buf = append(buf, src[i])
			i++
		}
		if i >= len(src) {
			return "", false
		}
		if prev != '\\' || i+1 >= len(src) || src[i+1] == '\n' {
			i++
			break
		}
		buf[len(buf)-1] = '"'
		i++
	}
	if i != len(src) {
		return "", false
	}
	return string(buf), true
}
