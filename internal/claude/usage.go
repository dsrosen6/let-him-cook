package claude

import (
	"encoding/json/v2"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// rateLimit is the message with which Claude Code 2.1.358 reports the usage. None of it
// is documented, so whatever is missing is only not known.
type rateLimit struct {
	Info struct {
		Status string  `json:"status"`
		Type   string  `json:"rateLimitType"` // the window that the status is about
		Resets float64 `json:"resetsAt"`
		All    struct {
			FiveHour window `json:"five_hour"`
			Week     window `json:"seven_day"`
		} `json:"unifiedWindows"`
		Scopes struct {
			// Claimed is the limit that the session's model has to itself. Those of other
			// models have no name that says which model it is.
			Claimed struct {
				Used    *float64 `json:"utilization"`
				Resets  float64  `json:"resets_at"`
				AtLimit bool     `json:"at_limit"`
			} `json:"claimed"`
		} `json:"usageScopes"`
	} `json:"rate_limit_info"`
}

type window struct {
	Used   *float64 `json:"utilization"` // 1 is all of it
	Resets float64  `json:"resetsAt"`
	Status string   `json:"status"`
}

const rejected = "rejected"

// readUsage returns the figures in a message, if it has any.
func readUsage(line []byte, model string) (u run.Usage, known bool) {
	var message rateLimit
	if json.Unmarshal(line, &message) != nil {
		return run.Usage{}, false
	}
	info := message.Info
	read := func(used *float64, resets float64, full bool) run.Window {
		if resets <= 0 || used == nil && !full {
			return run.Window{}
		}
		w := run.Window{Resets: time.Unix(int64(resets), 0).UTC()}
		if used != nil {
			w.Used = *used
		}
		if full {
			w.Used = max(w.Used, 1)
		}
		return w
	}
	u.FiveHour = read(info.All.FiveHour.Used, info.All.FiveHour.Resets, info.All.FiveHour.Status == rejected)
	u.Week = read(info.All.Week.Used, info.All.Week.Resets, info.All.Week.Status == rejected)
	ofModel := read(info.Scopes.Claimed.Used, info.Scopes.Claimed.Resets, info.Scopes.Claimed.AtLimit)
	if info.Status == rejected {
		if full := read(nil, info.Resets, true); !full.Resets.IsZero() {
			switch info.Type {
			case "five_hour":
				u.FiveHour = full
			case "seven_day":
				u.Week = full
			case "seven_day_opus", "seven_day_sonnet":
				ofModel = full
			}
		}
	}
	if !ofModel.Resets.IsZero() {
		u.Models = map[string]run.Window{model: ofModel}
	}
	return u, u.FiveHour != (run.Window{}) || u.Week != (run.Window{}) || len(u.Models) > 0
}
