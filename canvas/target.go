package canvas

import (
	"net/url"
	"regexp"
	"strings"
)

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type Target struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

func validKind(kind string) bool {
	return kind == "song" || kind == "artist" || kind == "album" || kind == "playlist"
}

// TargetFromLink mirrors the links accepted by the Canvas upload page.
func TargetFromLink(link string) (Target, bool) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Port() != "" {
		return Target{}, false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	parts := strings.FieldsFunc(u.Path, func(r rune) bool { return r == '/' })
	if len(parts) == 0 {
		return Target{}, false
	}
	pick := func(kind, id string) (Target, bool) {
		if !validKind(kind) || !safeID.MatchString(id) {
			return Target{}, false
		}
		return Target{Kind: kind, ID: id}, true
	}
	if host == "youtu.be" {
		if len(parts[0]) == 11 {
			return pick("song", parts[0])
		}
		return Target{}, false
	}
	if host != "ciel.party" && host != "music.youtube.com" && host != "youtube.com" && host != "m.youtube.com" {
		return Target{}, false
	}
	switch parts[0] {
	case "watch":
		id := u.Query().Get("v")
		if len(id) == 11 {
			return pick("song", id)
		}
	case "playlist":
		return pick("playlist", u.Query().Get("list"))
	case "channel":
		if len(parts) >= 2 {
			return pick("artist", parts[1])
		}
	case "browse":
		if len(parts) >= 2 {
			id := parts[1]
			switch {
			case strings.HasPrefix(id, "MPRE"):
				return pick("album", id)
			case strings.HasPrefix(id, "UC"):
				return pick("artist", id)
			case strings.HasPrefix(id, "VL"):
				return pick("playlist", strings.TrimPrefix(id, "VL"))
			}
		}
	case "open":
		if len(parts) >= 3 {
			return pick(parts[1], parts[2])
		}
	}
	return Target{}, false
}

func (t Target) key() string { return "canvas/" + t.Kind + "/" + t.ID + ".mp4" }
