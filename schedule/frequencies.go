package schedule

import (
	"strconv"
	"strings"
	"time"
)

const (
	minuteField = iota
	hourField
	dayField
	monthField
	weekdayField
)

func (t *Task) set(field int, value string) *Task {
	t.fields[field] = value

	return t
}

func list[T ~int](values ...T) string {
	text := make([]string, len(values))
	for i, v := range values {
		text[i] = strconv.Itoa(int(v))
	}

	return strings.Join(text, ",")
}

// Cron replaces the task's schedule with a five-field cron expression, such as
// "*/5 8-17 * * MON-FRI". Fields accept lists, ranges, steps, and month or
// weekday names, and the day-of-month field accepts L for the last day of the
// month. When both day-of-month and day-of-week are restricted, the task runs
// on any day matching either field.
func (t *Task) Cron(expression string) *Task {
	fields, err := splitFields(expression)
	if err != nil {
		return t.fail("%v", err)
	}
	copy(t.fields[:], fields)

	return t
}

// EveryMinute runs the task every minute, which is the default frequency.
func (t *Task) EveryMinute() *Task { return t.set(minuteField, "*") }

// EverySecond runs the task every second within each minute matched by the
// task's other schedule fields.
func (t *Task) EverySecond() *Task { return t.repeatEvery(time.Second) }

// EveryTwoSeconds runs the task every two seconds within each due minute.
func (t *Task) EveryTwoSeconds() *Task { return t.repeatEvery(2 * time.Second) }

// EveryFiveSeconds runs the task every five seconds within each due minute.
func (t *Task) EveryFiveSeconds() *Task { return t.repeatEvery(5 * time.Second) }

// EveryTenSeconds runs the task every ten seconds within each due minute.
func (t *Task) EveryTenSeconds() *Task { return t.repeatEvery(10 * time.Second) }

// EveryFifteenSeconds runs the task every fifteen seconds within each due
// minute.
func (t *Task) EveryFifteenSeconds() *Task { return t.repeatEvery(15 * time.Second) }

// EveryTwentySeconds runs the task every twenty seconds within each due
// minute.
func (t *Task) EveryTwentySeconds() *Task { return t.repeatEvery(20 * time.Second) }

// EveryThirtySeconds runs the task every thirty seconds within each due
// minute.
func (t *Task) EveryThirtySeconds() *Task { return t.repeatEvery(30 * time.Second) }

func (t *Task) repeatEvery(d time.Duration) *Task {
	t.repeat = d

	return t.EveryMinute()
}

// EveryTwoMinutes runs the task every two minutes starting at minute 0.
func (t *Task) EveryTwoMinutes() *Task { return t.set(minuteField, "*/2") }

// EveryThreeMinutes runs the task every three minutes starting at minute 0.
func (t *Task) EveryThreeMinutes() *Task { return t.set(minuteField, "*/3") }

// EveryFourMinutes runs the task every four minutes starting at minute 0.
func (t *Task) EveryFourMinutes() *Task { return t.set(minuteField, "*/4") }

// EveryFiveMinutes runs the task every five minutes starting at minute 0.
func (t *Task) EveryFiveMinutes() *Task { return t.set(minuteField, "*/5") }

// EveryTenMinutes runs the task every ten minutes starting at minute 0.
func (t *Task) EveryTenMinutes() *Task { return t.set(minuteField, "*/10") }

// EveryFifteenMinutes runs the task every fifteen minutes starting at minute
// 0.
func (t *Task) EveryFifteenMinutes() *Task { return t.set(minuteField, "*/15") }

// EveryThirtyMinutes runs the task every thirty minutes starting at minute 0.
func (t *Task) EveryThirtyMinutes() *Task { return t.set(minuteField, "*/30") }

// Hourly runs the task at the start of every hour.
func (t *Task) Hourly() *Task { return t.HourlyAt(0) }

// HourlyAt runs the task every hour at the given minute, from 0 to 59.
func (t *Task) HourlyAt(minute int) *Task {
	return t.set(minuteField, strconv.Itoa(minute)).set(hourField, "*")
}

// EveryTwoHours runs the task every two hours starting at midnight.
func (t *Task) EveryTwoHours() *Task { return t.everyHours(2) }

// EveryThreeHours runs the task every three hours starting at midnight.
func (t *Task) EveryThreeHours() *Task { return t.everyHours(3) }

// EveryFourHours runs the task every four hours starting at midnight.
func (t *Task) EveryFourHours() *Task { return t.everyHours(4) }

// EverySixHours runs the task every six hours starting at midnight.
func (t *Task) EverySixHours() *Task { return t.everyHours(6) }

func (t *Task) everyHours(hours int) *Task {
	return t.set(minuteField, "0").set(hourField, "*/"+strconv.Itoa(hours))
}

// Daily runs the task every day at midnight.
func (t *Task) Daily() *Task { return t.At("00:00") }

// DailyAt runs the task every day at the given 24-hour time, such as "13:00".
func (t *Task) DailyAt(at string) *Task { return t.At(at) }

// At sets the 24-hour time of day when the task runs, such as "13:00", while
// preserving its day, month, and weekday fields.
func (t *Task) At(at string) *Task {
	minutes, err := parseTime(at)
	if err != nil {
		return t.fail("%v", err)
	}

	return t.set(minuteField, strconv.Itoa(minutes%60)).set(hourField, strconv.Itoa(minutes/60))
}

// TwiceDaily runs the task every day at the two given hours, at minute 0.
func (t *Task) TwiceDaily(first, second int) *Task { return t.TwiceDailyAt(first, second, 0) }

// TwiceDailyAt runs the task every day at the two given hours and minute.
func (t *Task) TwiceDailyAt(first, second, minute int) *Task {
	return t.set(minuteField, strconv.Itoa(minute)).set(hourField, list(first, second))
}

// Weekly runs the task every Sunday at midnight.
func (t *Task) Weekly() *Task { return t.Daily().Sundays() }

// WeeklyOn runs the task every week on the given weekday at a 24-hour time
// such as "08:00".
func (t *Task) WeeklyOn(day time.Weekday, at string) *Task { return t.Days(day).At(at) }

// Days restricts the task to run only on the given days of the week.
func (t *Task) Days(days ...time.Weekday) *Task {
	return t.set(weekdayField, list(days...))
}

// Weekdays restricts the task to run only from Monday through Friday.
func (t *Task) Weekdays() *Task { return t.set(weekdayField, "1-5") }

// Weekends restricts the task to run only on Saturday and Sunday.
func (t *Task) Weekends() *Task { return t.set(weekdayField, "0,6") }

// Mondays restricts the task to run only on Mondays.
func (t *Task) Mondays() *Task { return t.Days(time.Monday) }

// Tuesdays restricts the task to run only on Tuesdays.
func (t *Task) Tuesdays() *Task { return t.Days(time.Tuesday) }

// Wednesdays restricts the task to run only on Wednesdays.
func (t *Task) Wednesdays() *Task { return t.Days(time.Wednesday) }

// Thursdays restricts the task to run only on Thursdays.
func (t *Task) Thursdays() *Task { return t.Days(time.Thursday) }

// Fridays restricts the task to run only on Fridays.
func (t *Task) Fridays() *Task { return t.Days(time.Friday) }

// Saturdays restricts the task to run only on Saturdays.
func (t *Task) Saturdays() *Task { return t.Days(time.Saturday) }

// Sundays restricts the task to run only on Sundays.
func (t *Task) Sundays() *Task { return t.Days(time.Sunday) }

// Monthly runs the task on the first day of every month at midnight.
func (t *Task) Monthly() *Task { return t.MonthlyOn(1, "00:00") }

// MonthlyOn runs the task every month on the given day, from 1 to 31, at a
// 24-hour time such as "15:00".
func (t *Task) MonthlyOn(day int, at string) *Task {
	return t.set(dayField, strconv.Itoa(day)).At(at)
}

// DaysOfMonth runs the task at midnight on the given days of every month, from
// 1 to 31. Chain [Task.At] to run at a different time of day.
func (t *Task) DaysOfMonth(days ...int) *Task {
	return t.Daily().set(dayField, list(days...))
}

// TwiceMonthly runs the task on two days of every month at a 24-hour time such
// as "13:00".
func (t *Task) TwiceMonthly(first, second int, at string) *Task {
	return t.DaysOfMonth(first, second).At(at)
}

// LastDayOfMonth runs the task on the last day of every month at a 24-hour
// time such as "15:00".
func (t *Task) LastDayOfMonth(at string) *Task {
	return t.set(dayField, "L").At(at)
}

// Quarterly runs the task at midnight on the first day of January, April,
// July, and October.
func (t *Task) Quarterly() *Task { return t.QuarterlyOn(1, "00:00") }

// QuarterlyOn runs the task on the given day of January, April, July, and
// October at a 24-hour time such as "14:00".
func (t *Task) QuarterlyOn(day int, at string) *Task {
	return t.MonthlyOn(day, at).set(monthField, "1,4,7,10")
}

// Yearly runs the task on January 1 at midnight.
func (t *Task) Yearly() *Task { return t.YearlyOn(time.January, 1, "00:00") }

// YearlyOn runs the task every year on the given month and day at a 24-hour
// time such as "17:00".
func (t *Task) YearlyOn(month time.Month, day int, at string) *Task {
	return t.MonthlyOn(day, at).set(monthField, strconv.Itoa(int(month)))
}
