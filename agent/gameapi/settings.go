package gameapi

import (
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// tunables are the game side's settings in force: the Config's values (the defaults), overlaid with the settings
// fleet sends in the slot config (arena plan P1.2 D5, D27). Apply replaces them; s.mu guards them.
type tunables struct {
	heartbeat, watchdog, confirm       time.Duration
	logFlush, dumpScan, expiryMargin   time.Duration
	events, logPerMinute, logLineBytes int
	logMaxFiles                        int
	dumpHashMax                        int64
}

func (c *Config) tunables() tunables {
	return tunables{heartbeat: c.HeartbeatEvery, watchdog: c.Watchdog, confirm: c.ConfirmWithin, logFlush: c.LogFlush,
		dumpScan: c.DumpScan, expiryMargin: c.ExpiryMargin, events: c.EventsPerSecond, logPerMinute: c.LogBytesPerMinute,
		logLineBytes: c.LogLineBytes, logMaxFiles: c.LogMaxFiles, dumpHashMax: c.DumpHashMax}
}

// with overlays the settings st sets; a zero or negative value is ignored, as the setting's range in arena excludes
// it.
func (t tunables) with(st *natsapi.AgentSettings) tunables {
	if st == nil {
		return t
	}
	Duration(&t.heartbeat, st.GetHeartbeat())
	Duration(&t.watchdog, st.GetWatchdog())
	Duration(&t.confirm, st.GetConfirm())
	Duration(&t.logFlush, st.GetLogFlush())
	Duration(&t.dumpScan, st.GetDumpScan())
	Duration(&t.expiryMargin, st.GetExpiryMargin())
	Count(&t.events, st.EventsPerSecond)
	Count(&t.logPerMinute, st.LogBytesPerMinute)
	Count(&t.logLineBytes, st.LogLineBytes)
	Count(&t.logMaxFiles, st.LogMaxFiles)
	if v := st.GetDumpHashMaxBytes(); st.DumpHashMaxBytes != nil && v > 0 {
		t.dumpHashMax = int64(min(v, 1<<62)) //nolint:gosec // bounded above
	}
	return t
}

// Duration sets *d to v when v is set and positive.
func Duration(d *time.Duration, v *durationpb.Duration) {
	if v != nil && v.AsDuration() > 0 {
		*d = v.AsDuration()
	}
}

// Count sets *n to *v when v is set and positive.
func Count(n *int, v *uint32) {
	if v != nil && *v > 0 {
		*n = int(*v)
	}
}

// settings are the tunables in force.
func (s *Slot) settings() tunables {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tun
}
