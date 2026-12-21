package bus

// Agent-facing resource leases with a queue (#107, ADR 0041). They are
// unrelated to the `leases` table and LeaseKind, which elect the maintenance
// and codex-wake leaders.

// LeaseSenderName is the reserved sender of lease notices; registering it is refused.
const LeaseSenderName = "agentbus-lease"

// Message types of the notices the bus sends; send refuses both.
const (
	LeaseGrantedType = "lease_granted"
	LeaseLostType    = "lease_lost"
)

// TTL in seconds: 0 or omitted means the default; 1 to the max is accepted.
const (
	LeaseDefaultTTLSeconds = 900
	LeaseMaxTTLSeconds     = 7200
)
