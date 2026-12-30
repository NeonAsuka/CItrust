package main

import "time"

type TriggerMode string

const (
	CountOrAge TriggerMode = "count-or-age"
	Immediate  TriggerMode = "immediate"
	Scheduled  TriggerMode = "scheduled"
)

// Window is a half-open interval of local clock minutes in one calendar day.
type Window struct {
	Zone                   *time.Location
	StartMinute, EndMinute int
}

func (w Window) activeDay(now time.Time) (string, bool) {
	local := now.In(w.Zone)
	minute := local.Hour()*60 + local.Minute()
	return local.Format("2006-01-02"), minute >= w.StartMinute && minute < w.EndMinute
}

type Trigger struct {
	Mode    TriggerMode
	Count   int
	MaxWait time.Duration
	Window  Window
}

func (t Trigger) due(now time.Time, count int, oldest time.Time, lastDay string) (day string, due bool) {
	if count == 0 {
		return "", false
	}
	switch t.Mode {
	case CountOrAge:
		return "", count >= t.Count || now.Sub(oldest) >= t.MaxWait
	case Immediate:
		return "", true
	case Scheduled:
		day, active := t.Window.activeDay(now)
		return day, active && day != lastDay
	default:
		return "", false
	}
}

type ReleasePolicy struct {
	// A nil window allows every newly verified tip to be released.
	Window *Window
}

func (p ReleasePolicy) due(now time.Time, lastDay string) (day string, due bool) {
	if p.Window == nil {
		return "", true
	}
	day, active := p.Window.activeDay(now)
	return day, active && day != lastDay
}

func defaultTrigger() Trigger {
	return Trigger{Mode: CountOrAge, Count: 10, MaxWait: 20 * time.Minute}
}
