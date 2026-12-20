package config

import "regexp"

// MaxTagLen caps a tag at 32 characters in total.
const MaxTagLen = 32

// tagRe is the tag rule (ADR 0009 amendment 2026-10-06): a-z, 0-9 and -, with
// at most one colon between other characters.
var tagRe = regexp.MustCompile(`^[a-z0-9-]+(:[a-z0-9-]+)?$`)

// ValidTag reports whether t (already lowercased) is a storable tag.
func ValidTag(t string) bool { return len(t) <= MaxTagLen && tagRe.MatchString(t) }

// DefaultTags is the core tag vocabulary, the order of the using-agentbus
// skill's references/tag-vocabulary.md.
func DefaultTags() []string {
	return []string{
		"deployment", "release", "migration", "ci", "rollback", "infra",
		"started", "succeeded", "failed",
		"blocked", "needs-human", "breaking",
		"change", "area:api-schema", "area:db-schema", "area:config", "area:dependency",
		"handoff", "review", "maintenance", "upgrade",
		"env:prod", "env:staging", "env:dev", "env:local",
		"kind:gotcha", "kind:workaround", "kind:howto",
		"area:aws", "area:terraform", "area:go", "area:node", "area:docker", "area:gh", "area:macos",
	}
}
