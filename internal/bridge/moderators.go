package bridge

import (
	"strings"
	"sync/atomic"
	"time"
)

// Moderators (moderators in beacon.toml, by XUID) have part of the admins' moderation
// commands: /kick, /mutelist, /banlist, and /ban and /mute for at most moderatorMaxBan, with
// /unban and /unmute only on the bans and mutes they made themselves. They can't act on admins or other moderators. A
// Java proxy can give the same to Java players (moderation_java.go, role=moderator).

// moderatorMaxBan is the longest ban a moderator may give.
const moderatorMaxBan = 24 * time.Hour

// moderatorCommands are the moderation commands moderators have.
var moderatorCommands = map[string]bool{
	"kick": true, "mute": true, "unmute": true, "mutelist": true, "banlist": true, "ban": true, "unban": true,
}

var moderators atomic.Pointer[map[string]bool]

// SetModerators sets the moderators, by XUID.
func SetModerators(list []string) {
	set := map[string]bool{}
	for _, m := range list {
		if m = strings.TrimSpace(m); m != "" {
			set[m] = true
		}
	}
	moderators.Store(&set)
}

// isModerator reports whether a player is one of the moderators. By XUID only: a gamertag can be
// renamed, and taken by someone else. name is not used.
func isModerator(xuid, _ string) bool {
	set := moderators.Load()
	return set != nil && xuid != "" && (*set)[xuid]
}

// isStaff reports whether a target is an admin or moderator of either edition.
func (n *Network) isStaff(xuid, name string) bool {
	if isJavaKey(xuid) {
		return n.moderation().javaRole(xuid) != ""
	}
	return n.IsAdmin(xuid, name) || isModerator(xuid, name)
}

// moderator reports whether this session acts as a moderator: a player in game who is one (and not
// an admin), or a Java proxy's moderator (ModerateAs).
func (s *switchSession) moderator() bool {
	if s.reply != nil && s.pp == nil {
		return s.limited
	}
	return !s.isAdmin() && isModerator(s.id.XUID, s.id.DisplayName)
}

// byID is who made a ban, to know later whether they may lift it: an XUID, or java:<name>.
func (s *switchSession) byID() string { return s.id.XUID }

// moderatorRefuses checks a moderator's command and says why it may not run, if so.
func (s *switchSession) moderatorRefuses(name string, args []string) (string, bool) {
	if !moderatorCommands[name] {
		return "Moderators can't use /" + name + ".", true
	}
	if len(args) == 0 {
		return "", false
	}
	switch name {
	case "ban", "mute", "kick":
		if t, ok := s.n.findTarget(args[0]); ok && s.n.isStaff(t.xuid, t.name) {
			return t.name + " is staff.", true
		}
	}
	if name == "ban" || name == "mute" {
		d, _ := modArgs(args[1:])
		if d <= 0 || d > moderatorMaxBan {
			return "Moderators can " + name + " for up to 1 day: /" + name + " <player> <time, up to 1d> [reason].", true
		}
	}
	if name == "unmute" {
		// Like /unban: only the mutes they gave. So a moderator can't lift a mute on themselves, or
		// one an admin gave.
		m := s.n.moderation()
		key, ok := s.n.listedTarget(m.Mutes, args[0])
		if ok {
			m.mu.Lock()
			e := m.Mutes[key]
			m.mu.Unlock()
			if e.XUID == s.id.XUID {
				return "You can't unmute yourself.", true
			}
			if e.ByID == "" || e.ByID != s.byID() {
				return "You can only unmute players you muted.", true
			}
		}
	}
	if name == "unban" {
		m := s.n.moderation()
		key, ok := s.n.listedTarget(m.Bans, args[0])
		if ok {
			m.mu.Lock()
			e := m.Bans[key]
			m.mu.Unlock()
			if e.ByID == "" || e.ByID != s.byID() {
				return "You can only unban players you banned.", true
			}
		}
	}
	return "", false
}
