package meshcentral

import (
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
)

// Session is one user's open connections of one kind to a device, as the
// device's agent reports them to the server: from the web UI, MCC,
// meshctrl, meshcmd or any other tool. A route counts while a connection
// through it is open.
type Session struct {
	Kind  string // Desktop, Terminal, Files, TCP routing, UDP routing
	User  string // user ID, with "/guest:<base64 name>" for a guest of a sharing link
	Count int
}

// sessionKinds are the agent's session types, in the web UI's order. With
// desktop multiplexing the server reports the desktop's viewers as
// multidesk, and kvm holds only the server.
var sessionKinds = []struct{ key, name string }{
	{"multidesk", "Desktop"}, {"kvm", "Desktop"}, {"terminal", "Terminal"}, {"files", "Files"},
	{"tcp", "TCP routing"}, {"udp", "UDP routing"},
}

// parseSessions reads a node's sessions, {type: {userid: count}}. Help
// requests, agent messages and the battery the agent reports with them
// aren't connections and are left out.
func parseSessions(v interface{}) []Session {
	m := obj(v)
	var out []Session
	for _, k := range sessionKinds {
		if k.key == "kvm" && m["multidesk"] != nil {
			continue
		}
		users := obj(m[k.key])
		ids := make([]string, 0, len(users))
		for id := range users {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			// "busy" counts desktop sessions of the agent's own, no user.
			if n := int(numOr(users[id])); n > 0 && strings.HasPrefix(id, "user/") {
				out = append(out, Session{k.name, id, n})
			}
		}
	}
	return out
}

// ownUserID is the signed-in user's ID, from the server's userinfo.
var ownUserID atomic.Value

func handleUserInfoCommand(command map[string]interface{}) {
	ownUserID.Store(str(get(command, "userinfo", "_id")))
}

// UserName is the session's user name, a guest's after the name of the
// user who shared the link, as the web UI shows it. own is true for the
// signed-in user's own sessions, from any app.
func (s Session) UserName() (name string, own bool) {
	parts := strings.SplitN(s.User, "/", 4)
	if len(parts) < 3 {
		return s.User, false
	}
	me, _ := ownUserID.Load().(string)
	name, own = parts[2], strings.Join(parts[:3], "/") == me
	if len(parts) == 4 && strings.HasPrefix(parts[3], "guest:") {
		if g, err := base64.StdEncoding.DecodeString(parts[3][6:]); err == nil {
			name += " - " + string(g)
			own = false
		}
	}
	return name, own
}

// SessionUsers are the users with sessions, each once in the order of the
// first, the signed-in user as "you".
func SessionUsers(sessions []Session) []string {
	var out []string
	for _, s := range sessions {
		name, own := s.UserName()
		if own {
			name = "you"
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// SessionRows are a device's sessions by kind, as "bob ×2, alex (you)".
func SessionRows(sessions []Session) []DetailRow {
	var g rows
	for i, s := range sessions {
		name, own := s.UserName()
		if own {
			name += " (you)"
		}
		if s.Count > 1 {
			name += " ×" + strconv.Itoa(s.Count)
		}
		if i > 0 && sessions[i-1].Kind == s.Kind {
			g[len(g)-1].Value[0].Text += ", " + name
		} else {
			g.add(s.Kind, name)
		}
	}
	return g
}
