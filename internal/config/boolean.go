package config

import "strings"

// boolean reads an HTCondor boolean knob (true/false, yes/no, 1/0, t/f).
func (r *reader) boolean(knob string, def bool) bool {
	v := strings.ToLower(r.str(knob, ""))
	switch v {
	case "":
		return def
	case "true", "t", "yes", "y", "1", "on":
		return true
	case "false", "f", "no", "n", "0", "off":
		return false
	}
	r.errf(knob, "must be true or false, not %q", v)
	return def
}
