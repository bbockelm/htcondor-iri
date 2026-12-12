package jobspec

import (
	"regexp"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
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
//   - a backslash has no spelling in a value, and one before the closing
//     quote escapes it;
//   - a double quote would end the value.
//
// A string that is not SubmitSafe is set on the job ad after the submit,
// while the job is held (see Submission.Exact).
func SubmitSafe(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '$' || r == '\\' || r == '"' {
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
		}
	}
	if strings.TrimSpace(path) != path {
		return "begins or ends with white space"
	}
	return ""
}

// Literal is s as a ClassAd string literal, spelled as golang-htcondor
// spells the attribute values it submits, so that the schedd parses it
// back to exactly s.
func Literal(s string) string {
	ad := classad.New()
	ad.InsertAttrString("v", s)
	e, _ := ad.Lookup("v")
	return e.String()
}
