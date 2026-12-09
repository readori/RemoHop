package hostd

// Notices and audit entries from services. Most services are a stream that
// the permission check (policy.go) lets through and that the audit log
// records once per session and feature. A few do something the people at
// the computer should hear about while it goes on (a viewer talking
// through its speakers, internal/svc/desktop/talk.go; a remote desktop
// session being recorded, recording.go), and record when it starts and
// when it ends. These are the hooks they use; a service finds
// its Session with SessionOf.

// Notice is something a session does that the people at the computer
// should know while it goes on. Config.OnNotice receives it.
type Notice struct {
	// Kind names what goes on: NoticeTalk or NoticeRecording.
	Kind string
	// On is true when it starts and false when it ends.
	On bool
	// Session is the session's ID (Session.ID); Who names its client for
	// people (Session.Who).
	Session int
	Who     string
}

// NoticeTalk: a viewer talks through this computer's speakers.
const NoticeTalk = "talk"

// NoticeRecording: what a session's viewer sees of this computer's screen
// is being recorded on this computer (a remote desktop session on a grant
// that records; see Session.StartRecording).
const NoticeRecording = "recording"

// Notify tells the host's front end (Config.OnNotice) that the session
// started (on) or stopped doing kind.
func (s *Session) Notify(kind string, on bool) {
	if s == nil || s.host == nil || s.host.cfg.OnNotice == nil {
		return
	}
	s.host.cfg.OnNotice(Notice{Kind: kind, On: on, Session: s.id, Who: s.who()})
}

// Audit writes an entry to the host's audit log: the fields that name the
// session (address, identity, pairing name, login kind, grant) followed by
// kv, alternating keys and values. Values are cleaned (auth.CleanText) and
// bounded when written.
func (s *Session) Audit(event string, kv ...string) {
	if s == nil || s.host == nil {
		return
	}
	s.host.audit.add(event, s.fields(kv...)...)
}

// Who names the session's client for people: the name it gave itself, its
// pairing's name, or its key's fingerprint.
func (s *Session) Who() string { return s.who() }
