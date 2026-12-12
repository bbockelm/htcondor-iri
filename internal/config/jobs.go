package config

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Exclusive-node policies for AP mode (IRI_AP_EXCLUSIVE).
const (
	ExclusiveIgnore = "ignore"
	ExclusiveReject = "reject"
)

// JobsConfig holds the compute knobs that apply to every compute resource.
type JobsConfig struct {
	// APExclusive (IRI_AP_EXCLUSIVE) is what AP mode does with a JobSpec
	// asking for exclusive_node_use: "ignore" (default; the job shares
	// the execute node and the response notes it) or "reject" (501).
	APExclusive string

	// RecentWindow (IRI_JOB_RECENT_WINDOW, seconds, default 86400) is how
	// long a finished job still answers getJob and getJobs with
	// historical=false, as a batch system keeps a finished job in its
	// queue listing for a while.
	RecentWindow time.Duration

	// CustomAttributes (IRI_CUSTOM_ATTRIBUTES) maps each JobSpec
	// attributes.custom_attributes key a client may send to the job
	// attribute its value is stored in. Written as "key=JobAttr" pairs,
	// separated by commas or white space. Any other key is refused.
	CustomAttributes map[string]string
}

var (
	customKeyRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	jobAttrRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reservedAttr = map[string]bool{
		"owner": true, "user": true, "clusterid": true, "procid": true, "jobstatus": true,
		"iwd": true, "cmd": true, "arguments": true, "environment": true, "out": true, "err": true, "in": true,
		"irijob": true, "irijobspec": true, "irirequesthash": true, "idempotencykey": true,
		"iritestjob": true, "iriresource": true, "irinotes": true, "iripending": true,
	}
)

func (r *reader) jobs() JobsConfig {
	j := JobsConfig{}
	j.APExclusive = strings.ToLower(r.str("IRI_AP_EXCLUSIVE", ExclusiveIgnore))
	if j.APExclusive != ExclusiveIgnore && j.APExclusive != ExclusiveReject {
		r.errf("IRI_AP_EXCLUSIVE", "must be ignore or reject, not %q", j.APExclusive)
	}

	window := r.str("IRI_JOB_RECENT_WINDOW", "86400")
	if secs, err := strconv.ParseInt(window, 10, 64); err != nil || secs < 0 {
		r.errf("IRI_JOB_RECENT_WINDOW", "must be a number of seconds, not %q", window)
	} else {
		j.RecentWindow = time.Duration(secs) * time.Second
	}

	raw := r.str("IRI_CUSTOM_ATTRIBUTES", "")
	for _, pair := range strings.FieldsFunc(raw, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		key, attr, ok := strings.Cut(pair, "=")
		switch {
		case !ok || !customKeyRE.MatchString(key) || !jobAttrRE.MatchString(attr):
			r.errf("IRI_CUSTOM_ATTRIBUTES", "entry %q is not key=JobAttribute", pair)
			continue
		case reservedAttr[strings.ToLower(attr)]:
			r.errf("IRI_CUSTOM_ATTRIBUTES", "entry %q names job attribute %s, which htcondor-iri sets itself", pair, attr)
			continue
		}
		if j.CustomAttributes == nil {
			j.CustomAttributes = map[string]string{}
		}
		if _, dup := j.CustomAttributes[key]; dup {
			r.errf("IRI_CUSTOM_ATTRIBUTES", "key %q is listed twice", key)
			continue
		}
		j.CustomAttributes[key] = attr
	}
	return j
}

// QueueNames returns the queue_name values AP mode accepts for cr: the
// entries of IRI_COMPUTE_<name>_QUEUE (commas or white space), or
// "default" when it is unset. An entry "*" accepts any name.
func (cr ComputeResource) QueueNames() []string {
	names := strings.FieldsFunc(cr.Queue, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' })
	if len(names) == 0 {
		return []string{"default"}
	}
	return names
}
