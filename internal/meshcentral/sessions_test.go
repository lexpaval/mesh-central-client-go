package meshcentral

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSessions(t *testing.T) {
	ownUserID.Store("user//alice")
	defer ownUserID.Store("")

	// As the server sends it: the agent's counts by type and user, with the
	// battery and help requests beside them. "Q2Fyb2w=" is a guest, Carol.
	var node map[string]interface{}
	if err := json.Unmarshal([]byte(`{"_id":"node//1","sessions":{
		"terminal":{"user//bob":2,"user//alice":1},
		"kvm":{"user//bob":1,"busy":1},
		"tcp":{"user//alice":3},
		"files":{"user//bob/guest:Q2Fyb2w=":1},
		"help":{"Dave":"Printer is jammed"},
		"msg":{"0":{"msg":"Hello"}},
		"battery":{"state":"ac","level":80}}}`), &node); err != nil {
		t.Fatal(err)
	}
	got := parseSessions(node["sessions"])
	want := []Session{{"Desktop", "user//bob", 1}, {"Terminal", "user//alice", 1}, {"Terminal", "user//bob", 2},
		{"Files", "user//bob/guest:Q2Fyb2w=", 1}, {"TCP routing", "user//alice", 3}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseSessions = %+v\nwant %+v", got, want)
	}

	if users := SessionUsers(got); !reflect.DeepEqual(users, []string{"bob", "you", "bob - Carol"}) {
		t.Errorf("SessionUsers = %q", users)
	}
	var lines []string
	for _, r := range SessionRows(got) {
		lines = append(lines, r.Label+": "+r.Text())
	}
	if want := []string{"Desktop: bob", "Terminal: alice (you), bob ×2", "Files: bob - Carol", "TCP routing: alice (you) ×3"}; !reflect.DeepEqual(lines, want) {
		t.Errorf("rows = %q", lines)
	}

	// With desktop multiplexing kvm is the server's own connection.
	multi := parseSessions(map[string]interface{}{
		"kvm":       map[string]interface{}{"user//alice": 1.0},
		"multidesk": map[string]interface{}{"user//alice": 1.0, "user//bob": 1.0},
	})
	if want := []Session{{"Desktop", "user//alice", 1}, {"Desktop", "user//bob", 1}}; !reflect.DeepEqual(multi, want) {
		t.Errorf("multidesk = %+v", multi)
	}
	if parseSessions(nil) != nil {
		t.Error("no sessions should parse as nil")
	}

	// Search.
	devices := []Device{{Id: "a", Sessions: got}, {Id: "b"}, {Id: "c", Sessions: multi}}
	for _, c := range []struct{ q, want string }{
		{"session:", "ac"},
		{"s:terminal", "a"},
		{"s:desktop", "ac"},
		{"s:routing", "a"},
		{"s:carol", "a"},
		{"s:you", "ac"},
		{"!s:", "b"},
	} {
		got := ""
		s := ParseSearch(c.q)
		for i := range devices {
			if s.Match(&devices[i]) {
				got += devices[i].Id
			}
		}
		if got != c.want {
			t.Errorf("%q matched %q, want %q", c.q, got, c.want)
		}
	}
}

func TestSessionEvents(t *testing.T) {
	var got []NodeEvent
	OnNodeEvent = func(e NodeEvent) { got = append(got, e) }
	defer func() { OnNodeEvent = nil }()

	for _, msg := range []string{
		`{"action":"userinfo","userinfo":{"_id":"user//alice","name":"alice"}}`,
		`{"action":"event","event":{"action":"devicesessions","nodeid":"node//1","sessions":{"terminal":{"user//bob":1}}}}`,
		`{"action":"event","event":{"action":"devicesessions","nodeid":"node//1"}}`, // the last one closed
	} {
		var cmd map[string]interface{}
		if err := json.Unmarshal([]byte(msg), &cmd); err != nil {
			t.Fatal(err)
		}
		if cmd["action"] == "userinfo" {
			handleUserInfoCommand(cmd)
		} else {
			handleEventCommand(cmd)
		}
	}
	defer ownUserID.Store("")

	if me, _ := ownUserID.Load().(string); me != "user//alice" {
		t.Errorf("own user ID = %q", me)
	}
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2: %+v", len(got), got)
	}
	if e := got[0]; e.NodeID != "node//1" || !reflect.DeepEqual(e.Sessions, []Session{{"Terminal", "user//bob", 1}}) {
		t.Errorf("devicesessions: %+v", e)
	}
	if e := got[1]; e.NodeID != "node//1" || e.Sessions != nil {
		t.Errorf("devicesessions without sessions: %+v", e)
	}
}
