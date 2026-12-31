package claude

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// The lines are those of Claude Code 2.1.358, with real sessions and with a made-up API.
func TestUsageThatClaudeCodeReports(t *testing.T) {
	t.Parallel()
	at := func(used float64, resets int64) run.Window {
		return run.Window{Used: used, Resets: time.Unix(resets, 0).UTC()}
	}
	const windows = `"unifiedWindows":{"five_hour":{"utilization":0.58,"resetsAt":1000,"status":"allowed"},"seven_day":{"utilization":0.4,"resetsAt":2000,"status":"allowed"}}`
	five, week := at(0.58, 1000), at(0.4, 2000)
	for name, tt := range map[string]struct {
		info   string
		want   run.Usage
		silent bool // it reports nothing
	}{
		"both windows, and limits of other models": {
			info: `"status":"allowed","resetsAt":1000,"rateLimitType":"five_hour",` + windows +
				`,"usageScopes":{"claimed":null,"others":{"264d05e766ec":{"utilization":1,"resets_at":2000,"at_limit":true}}}`,
			want: run.Usage{FiveHour: five, Week: week},
		},
		"a limit of the session's model": {
			info: windows + `,"usageScopes":{"claimed":{"usage_scope":"abc","utilization":0.7,"resets_at":2000,"at_limit":false}}`,
			want: run.Usage{FiveHour: five, Week: week, Models: map[string]run.Window{"opus": at(0.7, 2000)}},
		},
		"that limit is reached": {
			info: windows + `,"usageScopes":{"claimed":{"usage_scope":"abc","utilization":0.99,"resets_at":2000,"at_limit":true}}`,
			want: run.Usage{FiveHour: five, Week: week, Models: map[string]run.Window{"opus": at(1, 2000)}},
		},
		"the week is over":          {info: `"status":"rejected","resetsAt":2000,"rateLimitType":"seven_day"`, want: run.Usage{Week: at(1, 2000)}},
		"the model's week is over":  {info: `"status":"rejected","resetsAt":2000,"rateLimitType":"seven_day_opus"`, want: run.Usage{Models: map[string]run.Window{"opus": at(1, 2000)}}},
		"no figures":                {info: `"status":"allowed","isUsingOverage":false`, silent: true},
		"a window without its use":  {info: `"unifiedWindows":{"five_hour":{"resetsAt":1000}}`, silent: true},
		"a window without its end":  {info: `"unifiedWindows":{"five_hour":{"utilization":0.5}}`, silent: true},
		"figures of another kind":   {info: `"unifiedWindows":{"five_hour":{"utilization":"much","resetsAt":1000}}`, silent: true},
		"a limit of unknown length": {info: `"status":"rejected","resetsAt":2000,"rateLimitType":"overage"`, silent: true},
	} {
		var got []run.Usage
		o := output{model: "opus", report: func(u run.Usage) { got = append(got, u) }}
		if _, err := o.Write([]byte(`{"type":"rate_limit_event","rate_limit_info":{` + tt.info + "}}\n")); err != nil {
			t.Fatal(err)
		}
		if tt.silent {
			if len(got) > 0 {
				t.Errorf("%s: got %+v", name, got)
			}
			continue
		}
		if len(got) != 1 || got[0].FiveHour != tt.want.FiveHour || got[0].Week != tt.want.Week || !maps.Equal(got[0].Models, tt.want.Models) {
			t.Errorf("%s: got %+v, want %+v", name, got, tt.want)
		}
	}
}

func TestAUsageLimitIsToldFromOtherEnds(t *testing.T) {
	t.Parallel()
	const end = `{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"terminal_reason":"api_error"`
	for name, tt := range map[string]struct {
		printed string
		limit   bool
		silent  bool
	}{
		"at a limit":                    {end + `,"api_error":"usage_limit_reached","result":"You've hit your 5-hour limit"}`, true, false},
		"429 for an unknown reason":     {end + "}", false, true},
		"nothing at all":                {"", false, true},
		"no answer":                     {`{"type":"result","is_error":false,"result":""}`, false, true},
		"another error":                 {`{"type":"result","subtype":"error_during_execution","is_error":true}`, false, false},
		"an answer that can't be read":  {`{"type":"result","structured_output":{"out`, false, false},
		"an answer that can't be used":  {`{"type":"result","structured_output":{"outcome":"perhaps"}}`, false, false},
		"a budget that is all used up":  {`{"type":"result","subtype":"error_max_budget_usd","is_error":true}`, false, false},
		"a token that is ended by then": {`{"type":"result","is_error":true,"api_error_status":401}`, false, false},
	} {
		var o output
		if _, err := o.Write([]byte(tt.printed)); err != nil {
			t.Fatal(err)
		}
		_, err := o.answer(0)
		if got := brokenCause(err) == run.AtLimit; got != tt.limit {
			t.Errorf("%s: a usage limit: %v, want %v (%v)", name, got, tt.limit, err)
		}
		if got := errors.Is(err, run.ErrSilent); got != tt.silent {
			t.Errorf("%s: without a word: %v, want %v (%v)", name, got, tt.silent, err)
		}
	}
}
