/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronSchedule represents a parsed 5-field UTC cron expression (min hour dom month dow).
type cronSchedule struct {
	minute  [60]bool
	hour    [24]bool
	dom     [32]bool
	month   [13]bool
	dow     [7]bool
	domWild bool
	dowWild bool
}

func parseCronSchedule(expr string) (*cronSchedule, error) {
	expr = strings.TrimSpace(expr)
	switch expr {
	case "@hourly":
		expr = "0 * * * *"
	case "@daily", "@midnight":
		expr = "0 0 * * *"
	case "@weekly":
		expr = "0 0 * * 0"
	case "@monthly":
		expr = "0 0 1 * *"
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron schedule %q must have 5 fields", expr)
	}
	s := &cronSchedule{
		domWild: fields[2] == "*",
		dowWild: fields[4] == "*",
	}
	if err := parseCronField(fields[0], 0, 59, s.minute[:]); err != nil {
		return nil, fmt.Errorf("cron minute %q: %w", fields[0], err)
	}
	if err := parseCronField(fields[1], 0, 23, s.hour[:]); err != nil {
		return nil, fmt.Errorf("cron hour %q: %w", fields[1], err)
	}
	if err := parseCronField(fields[2], 1, 31, s.dom[:]); err != nil {
		return nil, fmt.Errorf("cron day-of-month %q: %w", fields[2], err)
	}
	if err := parseCronField(fields[3], 1, 12, s.month[:]); err != nil {
		return nil, fmt.Errorf("cron month %q: %w", fields[3], err)
	}
	var dowRaw [8]bool
	if err := parseCronField(fields[4], 0, 7, dowRaw[:]); err != nil {
		return nil, fmt.Errorf("cron day-of-week %q: %w", fields[4], err)
	}
	copy(s.dow[:], dowRaw[:7])
	if dowRaw[7] {
		s.dow[0] = true
	}
	if s.next(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return nil, fmt.Errorf("cron schedule %q has no valid matching date", expr)
	}
	return s, nil
}

func parseCronField(field string, minVal, maxVal int, dst []bool) error {
	for part := range strings.SplitSeq(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty item")
		}
		step := 1
		rangePart := part
		if base, stepStr, hasStep := strings.Cut(part, "/"); hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid step %q", stepStr)
			}
			step = n
			rangePart = base
		}
		start, end := minVal, maxVal
		if rangePart != "*" {
			if aStr, bStr, hasDash := strings.Cut(rangePart, "-"); hasDash {
				a, err1 := strconv.Atoi(aStr)
				b, err2 := strconv.Atoi(bStr)
				if err1 != nil || err2 != nil || a < minVal || b > maxVal || a > b {
					return fmt.Errorf("invalid range %q", rangePart)
				}
				start, end = a, b
			} else {
				v, err := strconv.Atoi(rangePart)
				if err != nil || v < minVal || v > maxVal {
					return fmt.Errorf("invalid value %q", rangePart)
				}
				start = v
				if !strings.Contains(part, "/") {
					end = v
				}
			}
		}
		for i := start; i <= end; i += step {
			dst[i] = true
		}
	}
	return nil
}

// next returns the first UTC minute strictly after after that matches the schedule.
func (s *cronSchedule) next(after time.Time) time.Time {
	t := after.UTC().Truncate(time.Minute).Add(time.Minute)
	// Cover a full 4-year leap-year cycle so Feb 29 schedules match.
	limit := t.Add(1462 * 24 * time.Hour)
	for !t.After(limit) {
		if !s.month[t.Month()] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !s.hour[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, time.UTC)
			continue
		}
		if !s.minute[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

// dayMatches implements standard Vixie cron semantics: when both DOM and DOW
// are restricted (neither is "*"), a date matches if EITHER matches.
func (s *cronSchedule) dayMatches(t time.Time) bool {
	domMatch := s.dom[t.Day()]
	dowMatch := s.dow[t.Weekday()]
	if !s.domWild && !s.dowWild {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}
