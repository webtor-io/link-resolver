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

// Why a call is unsupported: the field reason of its log line, the rule that
// matched and never the engine's text.
const (
	whyNoRule      = "no_rule"      // the host is in no enabled rule
	whyNoExtractor = "no_extractor" // no extractor of the rule fits the address
	whyNoResult    = "no_result"    // the extractor fits but gave nothing
	whyNoVideo     = "no_video"     // the extractor says the post has no video
	whySetSize     = "set_size"     // a set of no entries or of more than links.MaxClipItems
)

// engineReasons are the reasons the driver may answer.
var engineReasons = []string{whyNoExtractor, whyNoResult, whyNoVideo}

// classes in the order of contract §1.3.
var classes = []string{
	classUnsupported, classUnavailable, classLogin, classGeo, classNoFormat, classNoRange, classSigned,
	classLocal, classRateLimited, classRefused, classNetwork, classTimeout, classOff, classBroken,
}
