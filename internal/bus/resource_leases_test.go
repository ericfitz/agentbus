package bus

import "testing"

// Trust boundary: only the bus writes the lease notice types.
func TestSendRefusesLeaseNoticeTypes(t *testing.T) {
	b, _ := twoAgents(t)
	for _, typ := range []string{LeaseGrantedType, LeaseLostType} {
		_, err := b.Send("Sam", SendInput{Channel: "dm/Pat", Subject: "s", Content: "x", Type: typ})
		wantCode(t, err, "validation")
	}
	if n := countRows(t, b, "SELECT count(*) FROM messages WHERE type IN ('"+LeaseGrantedType+"','"+LeaseLostType+"')"); n != 0 {
		t.Fatalf("%d lease notices written", n)
	}
}
