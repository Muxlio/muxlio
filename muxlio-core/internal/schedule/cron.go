package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type cron struct {
	fields          [5]map[int]bool
	dayAny, weekAny bool
	lastDayOfMonth  bool
	lastWeekdays    [7]bool
	ordinalWeekdays [7][5]bool
}

// Five fields support *, lists, inclusive ranges, and /steps. L selects the
// last calendar day or the last occurrence of a weekday. weekday#n matches
// the nth occurrence of that weekday in the month.
// Restricted day-of-month and day-of-week fields are combined with OR.
func parseCron(expression string) (*cron, error) {
	parts := strings.Fields(expression)
	if len(parts) != 5 {
		return nil, fmt.Errorf("cron requires five fields: minute, hour, day of month, month, weekday")
	}
	c := &cron{dayAny: parts[2] == "*", weekAny: parts[4] == "*"}
	mins := [5]int{0, 0, 1, 1, 0}
	maxs := [5]int{59, 23, 31, 12, 7}
	for i, part := range parts {
		c.fields[i] = map[int]bool{}
		for _, item := range strings.Split(part, ",") {
			if i == 2 && item == "L" {
				c.lastDayOfMonth = true
				continue
			}
			if i == 4 && strings.HasSuffix(item, "L") {
				if len(item) != 2 || item[0] < '0' || item[0] > '7' {
					return nil, fmt.Errorf("invalid last weekday %q", item)
				}
				c.lastWeekdays[int(item[0]-'0')%7] = true
				continue
			}
			if weekday, ordinal, ok := strings.Cut(item, "#"); i == 4 && ok {
				if len(weekday) != 1 || weekday[0] < '0' || weekday[0] > '7' ||
					len(ordinal) != 1 || ordinal[0] < '1' || ordinal[0] > '5' {
					return nil, fmt.Errorf("invalid ordinal weekday %q", item)
				}
				c.ordinalWeekdays[int(weekday[0]-'0')%7][ordinal[0]-'1'] = true
				continue
			}
			stepParts := strings.Split(item, "/")
			if len(stepParts) > 2 {
				return nil, fmt.Errorf("invalid cron field %q", part)
			}
			step := 1
			if len(stepParts) == 2 {
				var err error
				step, err = strconv.Atoi(stepParts[1])
				if err != nil || step < 1 || step > maxs[i]+1 {
					return nil, fmt.Errorf("invalid cron step")
				}
			}
			lo, hi := mins[i], maxs[i]
			if stepParts[0] != "*" {
				bounds := strings.Split(stepParts[0], "-")
				if len(bounds) > 2 {
					return nil, fmt.Errorf("invalid cron range")
				}
				var err error
				lo, err = strconv.Atoi(bounds[0])
				if err != nil {
					return nil, fmt.Errorf("invalid cron number")
				}
				hi = lo
				if len(bounds) == 2 {
					hi, err = strconv.Atoi(bounds[1])
					if err != nil {
						return nil, fmt.Errorf("invalid cron number")
					}
				} else if len(stepParts) == 2 {
					hi = maxs[i]
				}
			}
			if lo < mins[i] || hi > maxs[i] || lo > hi {
				return nil, fmt.Errorf("cron field out of range")
			}
			for v := lo; v <= hi; v += step {
				key := v
				if i == 4 && key == 7 {
					key = 0
				}
				c.fields[i][key] = true
			}
		}
	}
	return c, nil
}

func (c *cron) dateMatches(t time.Time) bool {
	if !c.fields[3][int(t.Month())] {
		return false
	}
	date, weekday := t.Day(), t.Weekday()
	day := c.fields[2][date]
	week := c.fields[4][int(weekday)] || c.ordinalWeekdays[weekday][(date-1)/7]
	if c.lastDayOfMonth || c.lastWeekdays[weekday] {
		lastDay := time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
		day = day || c.lastDayOfMonth && date == lastDay
		week = week || c.lastWeekdays[weekday] && date+7 > lastDay
	}
	match := day || week
	if c.dayAny || c.weekAny {
		match = day && week
	}
	return match
}

func (c *cron) timeMatches(t time.Time) bool {
	return c.fields[0][t.Minute()] && c.fields[1][t.Hour()]
}
