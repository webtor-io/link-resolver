package services

// Refusal classes: one vocabulary for Resolve and Locate (contract §1.3).
const (
	classUnsupported = "unsupported"
	classUnavailable = "unavailable"
	classLogin       = "login"
	classGeo         = "geo"
	classNoFormat    = "no_format"
	classNoRange     = "norange"
	classSigned      = "signed"
	classLocal       = "local"
	classRateLimited = "rate_limited"
	classRefused     = "refused"
	classNetwork     = "network"
	classTimeout     = "timeout"
	classOff         = "off"
	classBroken      = "broken"
)

// Outcomes of a call that is not a refusal.
const (
	outcomeOK         = "ok"
	outcomeCandidates = "candidates"
)

// classes in the order of contract §1.3.
var classes = []string{
	classUnsupported, classUnavailable, classLogin, classGeo, classNoFormat, classNoRange, classSigned,
	classLocal, classRateLimited, classRefused, classNetwork, classTimeout, classOff, classBroken,
}
