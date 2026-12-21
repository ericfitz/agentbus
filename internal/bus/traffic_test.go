package bus

import (
	"reflect"
	"testing"
	"time"
)

// putMsg inserts a raw message row: send refuses the lease types and stamps
// its own clock.
func putMsg(t *testing.T, b *Bus, channel, sender string, at time.Time, typ, metadata string, memoryID any, tags ...string) {
	t.Helper()
	var md any
	if metadata != "" {
		md = metadata
	}
	res, err := b.db.Exec(`INSERT INTO messages(channel,sender,context,created_at,type,content,metadata,memory_id) VALUES(?,?,?,?,?,?,?,?)`,
		channel, sender, "c", at.UnixMilli(), typ, "x", md, memoryID)
	if err != nil {
		t.Fatal(err)
	}
	seq, _ := res.LastInsertId()
	for _, tag := range tags {
		if _, err := b.db.Exec("INSERT INTO message_tags(seq,tag) VALUES(?,?)", seq, tag); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTrafficCountsChatByLocalDayChannelAndIdentity(t *testing.T) {
	b := newTestBus(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.FixedZone("test", -5*3600))
	b.Now = func() time.Time { return now }
	today := time.Date(2026, 12, 20, 0, 0, 0, 0, now.Location())
	yesterday := today.AddDate(0, 0, -1)
	at := func(h int) time.Time { return today.Add(time.Duration(h) * time.Hour) }
	const grant = "lease_granted"

	putMsg(t, b, "general/x", "Sam", today, "", "", nil, "review")
	putMsg(t, b, "general/x", "Sam/impl", at(9), "", "", nil, "review", "started")
	putMsg(t, b, "general/x", "Sam", today.Add(-time.Millisecond), "", "", nil, "started")
	putMsg(t, b, "general/x", "Pat", now.Add(-72*time.Hour), "", "", nil)
	putMsg(t, b, "dm/Sam", "Pat", at(8), "", "", nil)
	putMsg(t, b, "dm/Pat", "Sam", yesterday.Add(12*time.Hour), "", "", nil)
	putMsg(t, b, "dm/Pat", LeaseSenderName, at(7), grant, `{"lease":"r/db","wait_ms":"4000"}`, nil)
	putMsg(t, b, "memory/x", "Sam", at(9).Add(30*time.Minute), "", "", 1)
	putMsg(t, b, "general/x", "Sam", now.Add(-169*time.Hour), "", "", nil)
	putMsg(t, b, "dm/Pat/impl", LeaseSenderName, at(7).Add(30*time.Minute), grant, `{"lease":"r/db","wait_ms":"9000"}`, nil)
	putMsg(t, b, "dm/Kim", "Sam", at(7).Add(45*time.Minute), grant, `{"lease":"r/db","wait_ms":"99999"}`, nil)
	putMsg(t, b, "dm/Kim", LeaseSenderName, at(7).Add(50*time.Minute), LeaseLostType, `{"lease":"r/db"}`, nil)

	got, err := b.Traffic()
	if err != nil {
		t.Fatal(err)
	}
	review, started := TagCount{"review", 2}, TagCount{"started", 2}
	want := Traffic{
		Channels: []TrafficRow{
			{Name: "dm/*", Today: 5, Yesterday: 1, Window: 6, Tags: []TagCount{}},
			{Name: "general/x", Today: 2, Yesterday: 1, Window: 4, Tags: []TagCount{review, started}},
		},
		Identities: []TrafficRow{
			{Name: "Sam", Today: 3, Yesterday: 2, Window: 5, Tags: []TagCount{review, started}},
			{Name: "Pat", Today: 1, Yesterday: 0, Window: 2, Tags: []TagCount{}},
		},
		LeaseWaits: []LeaseWait{{Identity: "Pat", Grants: 2, LongestMs: 9000}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}
