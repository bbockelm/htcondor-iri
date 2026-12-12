package config

import "strings"

// CE-mode policies (IRI_CE_EXCLUSIVE, IRI_CE_MULTINODE).
const (
	CEExclusiveHonor  = "honor"
	CEExclusiveIgnore = "ignore"
	CEExclusiveReject = "reject"

	CEMultiNodeAuto = "auto"
	CEMultiNodeYes  = "yes"
	CEMultiNodeNo   = "no"
)

// CEConfig holds the knobs that apply only in CE mode.
type CEConfig struct {
	// Exclusive (IRI_CE_EXCLUSIVE) is what a JobSpec asking for
	// exclusive_node_use gets: "honor" (default; the batch job asks for
	// whole nodes), "ignore" (it does not, and the response notes it) or
	// "reject" (501).
	Exclusive string
	// MultiNode (IRI_CE_MULTINODE) says whether the CE's routes pass a
	// node count to the batch system: "auto" (default; each multi-node
	// job's routed ad is checked before submit), "yes" or "no" (node_count
	// above 1 answers 501).
	MultiNode string
	// RouterInfo (IRI_CE_JOB_ROUTER_INFO) is the command that checks a
	// would-be job against the CE's routes. Default
	// condor_ce_job_router_info.
	RouterInfo string
}

func (r *reader) ce() CEConfig {
	c := CEConfig{
		Exclusive:  strings.ToLower(r.str("IRI_CE_EXCLUSIVE", CEExclusiveHonor)),
		MultiNode:  strings.ToLower(r.str("IRI_CE_MULTINODE", CEMultiNodeAuto)),
		RouterInfo: r.str("IRI_CE_JOB_ROUTER_INFO", "condor_ce_job_router_info"),
	}
	switch c.Exclusive {
	case CEExclusiveHonor, CEExclusiveIgnore, CEExclusiveReject:
	default:
		r.errf("IRI_CE_EXCLUSIVE", "must be honor, ignore or reject, not %q", c.Exclusive)
	}
	switch c.MultiNode {
	case CEMultiNodeAuto, CEMultiNodeYes, CEMultiNodeNo:
	case "true":
		c.MultiNode = CEMultiNodeYes
	case "false":
		c.MultiNode = CEMultiNodeNo
	default:
		r.errf("IRI_CE_MULTINODE", "must be auto, yes or no, not %q", c.MultiNode)
	}
	return c
}
