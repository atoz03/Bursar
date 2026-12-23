package main

import (
	"sort"
	"time"
)

// 节假日活动的推荐预设：点击后把名称、时间、倍率与氛围特效填入表单，保存前都可以修改。
// 公历节日按年份推算；农历节日与节气查 holidayLunarDates，不访问外部网络。

// 氛围特效。auto 表示按预设选择（见 resolveHolidayEffect）；取值与 web/src/lib/holiday.ts 保持一致。
const (
	holidayEffectNone      = "none"
	holidayEffectAuto      = "auto"
	holidayEffectSnow      = "snow"
	holidayEffectFireworks = "lantern_fireworks"
	holidayEffectConfetti  = "confetti"
	holidayEffectPetals    = "petals"
	holidayEffectMatrix    = "matrix"
	holidayEffectHalloween = "halloween"
	holidayEffectMoonlight = "moonlight"
	holidayEffectFireflies = "fireflies"
)

var holidayEffects = map[string]bool{
	holidayEffectNone:      true,
	holidayEffectAuto:      true,
	holidayEffectSnow:      true,
	holidayEffectFireworks: true,
	holidayEffectConfetti:  true,
	holidayEffectPetals:    true,
	holidayEffectMatrix:    true,
	holidayEffectHalloween: true,
	holidayEffectMoonlight: true,
	holidayEffectFireflies: true,
}

const (
	holidayGroupStatutory   = "statutory"   // 法定节假日
	holidayGroupTraditional = "traditional" // 传统节日与节气
	holidayGroupFestival    = "festival"    // 其他节日
	holidayGroupCampus      = "campus"      // 校园与实验室
)

// holidayLunarDates 是 2025–2030 年农历节日与节气当天的公历日期（北京时间），按朔日与太阳黄经核算。
// 2027 与 2030 年正月的朔分别在 23:56 与次日 00:07，部分日历库会差一天，以这里为准。
// 表用完后预设列表不再给出这些节日，需要时在这里补充年份。
var holidayLunarDates = map[string][]string{
	"spring_festival": {"2025-01-29", "2026-02-17", "2027-02-06", "2028-01-26", "2029-02-13", "2030-02-03"},
	"qingming":        {"2025-04-04", "2026-04-05", "2027-04-05", "2028-04-04", "2029-04-04", "2030-04-05"},
	"dragon_boat":     {"2025-05-31", "2026-06-19", "2027-06-09", "2028-05-28", "2029-06-16", "2030-06-05"},
	"qixi":            {"2025-08-29", "2026-08-19", "2027-08-08", "2028-08-26", "2029-08-16", "2030-08-05"},
	"mid_autumn":      {"2025-10-06", "2026-09-25", "2027-09-15", "2028-10-03", "2029-09-22", "2030-09-12"},
	"double_ninth":    {"2025-10-29", "2026-10-18", "2027-10-08", "2028-10-26", "2029-10-16", "2030-10-05"},
	"winter_solstice": {"2025-12-21", "2026-12-22", "2027-12-22", "2028-12-21", "2029-12-21", "2030-12-22"},
	"laba":            {"2025-01-07", "2026-01-26", "2027-01-15", "2028-01-04", "2029-01-22", "2030-01-11"},
}

type holidayWindow struct {
	Start time.Time
	End   time.Time
}

type holidayPresetDef struct {
	Key    string
	Name   string
	Group  string
	Effect string
	// windows 返回 year 前后可能的时段，不要求有序。
	windows func(year int) []holidayWindow
}

// HolidayPreset 是一个预设最近一次尚未结束的时段。
type HolidayPreset struct {
	Key              string    `json:"key"`
	Name             string    `json:"name"`
	Group            string    `json:"group"`
	StartAt          time.Time `json:"start_at"`
	EndAt            time.Time `json:"end_at"`
	DiscountRate     float64   `json:"discount_rate"`
	AtmosphereEffect string    `json:"atmosphere_effect"`
}

func beijingHour(year int, month time.Month, day int, hour int) time.Time {
	return time.Date(year, month, day, hour, 0, 0, 0, beijingLocation)
}

// endOfBeijingDay 返回当天 23:59:59，界面按分钟显示为 23:59。
func endOfBeijingDay(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 23, 59, 59, 0, beijingLocation)
}

// solarHoliday 是固定公历日期的时段：从起始日的 startHour 点到结束日 23:59:59；结束月份早于起始月份时跨年。
func solarHoliday(startMonth time.Month, startDay int, startHour int, endMonth time.Month, endDay int) func(int) []holidayWindow {
	return func(year int) []holidayWindow {
		out := make([]holidayWindow, 0, 3)
		for y := year - 1; y <= year+1; y++ {
			endYear := y
			if endMonth < startMonth {
				endYear++
			}
			out = append(out, holidayWindow{
				Start: beijingHour(y, startMonth, startDay, startHour),
				End:   endOfBeijingDay(endYear, endMonth, endDay),
			})
		}
		return out
	}
}

// lunarHoliday 是查表节日的时段：从节日当天偏移 from 天到偏移 to 天。
func lunarHoliday(key string, from int, to int) func(int) []holidayWindow {
	return func(int) []holidayWindow {
		return lunarHolidayWindows(key, func(time.Time) (int, int) { return from, to })
	}
}

// lunarLongWeekend 是含节日当天的 3 天，尽量连上周末：周一、周二往前取，周日取前后各一天，其余从当天起。
func lunarLongWeekend(key string) func(int) []holidayWindow {
	return func(int) []holidayWindow {
		return lunarHolidayWindows(key, func(day time.Time) (int, int) {
			switch day.Weekday() {
			case time.Monday, time.Tuesday:
				return -2, 0
			case time.Sunday:
				return -1, 1
			}
			return 0, 2
		})
	}
}

func lunarHolidayWindows(key string, span func(day time.Time) (from int, to int)) []holidayWindow {
	out := make([]holidayWindow, 0, len(holidayLunarDates[key]))
	for _, raw := range holidayLunarDates[key] {
		day, err := time.ParseInLocation("2006-01-02", raw, beijingLocation)
		if err != nil {
			continue
		}
		from, to := span(day)
		start, end := day.AddDate(0, 0, from), day.AddDate(0, 0, to)
		out = append(out, holidayWindow{
			Start: start,
			End:   endOfBeijingDay(end.Year(), end.Month(), end.Day()),
		})
	}
	return out
}

// thanksgivingWindows 取 11 月第四个星期四当天。
func thanksgivingWindows(year int) []holidayWindow {
	out := make([]holidayWindow, 0, 3)
	for y := year - 1; y <= year+1; y++ {
		first := beijingHour(y, time.November, 1, 0)
		day := 1 + (int(time.Thursday)-int(first.Weekday())+7)%7 + 21
		out = append(out, holidayWindow{Start: beijingHour(y, time.November, day, 0), End: endOfBeijingDay(y, time.November, day)})
	}
	return out
}

var holidayPresetDefs = []holidayPresetDef{
	{"new_year", "元旦", holidayGroupStatutory, holidayEffectFireworks, solarHoliday(time.January, 1, 0, time.January, 3)},
	{"spring_eve", "除夕", holidayGroupStatutory, holidayEffectFireworks, lunarHoliday("spring_festival", -1, -1)},
	{"spring_festival", "春节", holidayGroupStatutory, holidayEffectFireworks, lunarHoliday("spring_festival", 0, 6)},
	// 清明以祭扫为主，不配喜庆特效。
	{"qingming", "清明节", holidayGroupStatutory, holidayEffectNone, lunarLongWeekend("qingming")},
	{"labor_day", "劳动节", holidayGroupStatutory, holidayEffectConfetti, solarHoliday(time.May, 1, 0, time.May, 5)},
	{"dragon_boat", "端午节", holidayGroupStatutory, holidayEffectFireflies, lunarLongWeekend("dragon_boat")},
	{"mid_autumn", "中秋节", holidayGroupStatutory, holidayEffectMoonlight, lunarLongWeekend("mid_autumn")},
	{"national_day", "国庆节", holidayGroupStatutory, holidayEffectFireworks, solarHoliday(time.October, 1, 0, time.October, 7)},

	{"lantern_festival", "元宵节", holidayGroupTraditional, holidayEffectFireworks, lunarHoliday("spring_festival", 14, 14)},
	{"qixi", "七夕节", holidayGroupTraditional, holidayEffectFireflies, lunarHoliday("qixi", 0, 0)},
	{"double_ninth", "重阳节", holidayGroupTraditional, holidayEffectPetals, lunarHoliday("double_ninth", 0, 0)},
	{"winter_solstice", "冬至", holidayGroupTraditional, holidayEffectSnow, lunarHoliday("winter_solstice", 0, 0)},
	{"laba", "腊八节", holidayGroupTraditional, holidayEffectSnow, lunarHoliday("laba", 0, 0)},

	{"valentines_day", "情人节", holidayGroupFestival, holidayEffectPetals, solarHoliday(time.February, 14, 0, time.February, 14)},
	{"womens_day", "妇女节", holidayGroupFestival, holidayEffectPetals, solarHoliday(time.March, 8, 0, time.March, 8)},
	{"april_fools", "愚人节", holidayGroupFestival, holidayEffectConfetti, solarHoliday(time.April, 1, 0, time.April, 1)},
	{"youth_day", "青年节", holidayGroupFestival, holidayEffectConfetti, solarHoliday(time.May, 4, 0, time.May, 4)},
	{"childrens_day", "儿童节", holidayGroupFestival, holidayEffectConfetti, solarHoliday(time.June, 1, 0, time.June, 1)},
	{"halloween", "万圣节", holidayGroupFestival, holidayEffectHalloween, solarHoliday(time.October, 31, 0, time.November, 1)},
	{"singles_day", "双十一", holidayGroupFestival, holidayEffectConfetti, solarHoliday(time.November, 11, 0, time.November, 11)},
	{"thanksgiving", "感恩节", holidayGroupFestival, holidayEffectPetals, thanksgivingWindows},
	{"christmas", "圣诞节", holidayGroupFestival, holidayEffectSnow, solarHoliday(time.December, 24, 18, time.December, 26)},
	{"christmas_new_year", "双旦连享", holidayGroupFestival, holidayEffectSnow, solarHoliday(time.December, 24, 18, time.January, 3)},
	{"new_years_eve", "跨年夜", holidayGroupFestival, holidayEffectFireworks, solarHoliday(time.December, 31, 18, time.January, 1)},

	{"winter_break", "寒假特惠", holidayGroupCampus, holidayEffectSnow, solarHoliday(time.January, 15, 0, time.February, 28)},
	{"graduation", "毕业季", holidayGroupCampus, holidayEffectConfetti, solarHoliday(time.June, 1, 0, time.June, 30)},
	{"summer_break", "暑假特惠", holidayGroupCampus, holidayEffectFireflies, solarHoliday(time.July, 15, 0, time.August, 31)},
	{"teachers_day", "教师节", holidayGroupCampus, holidayEffectPetals, solarHoliday(time.September, 10, 0, time.September, 10)},
	{"programmers_day", "1024程序员节", holidayGroupCampus, holidayEffectMatrix, solarHoliday(time.October, 24, 0, time.October, 24)},
}

func findHolidayPreset(key string) (holidayPresetDef, bool) {
	for _, def := range holidayPresetDefs {
		if def.Key == key {
			return def, true
		}
	}
	return holidayPresetDef{}, false
}

// resolveHolidayEffect 把 auto 换成预设推荐的特效；自定义活动用彩纸。
func resolveHolidayEffect(effect string, presetKey string) string {
	if effect != holidayEffectAuto {
		return effect
	}
	if def, ok := findHolidayPreset(presetKey); ok {
		return def.Effect
	}
	return holidayEffectConfetti
}

// holidayPresetsAt 返回每个预设在 now 之后最近一次尚未结束的时段，按开始时间升序；没有可用日期的预设不返回。
func holidayPresetsAt(now time.Time) []HolidayPreset {
	now = inBeijing(now)
	out := make([]HolidayPreset, 0, len(holidayPresetDefs))
	for _, def := range holidayPresetDefs {
		var next *holidayWindow
		for _, w := range def.windows(now.Year()) {
			if w.End.After(now) && (next == nil || w.Start.Before(next.Start)) {
				next = &holidayWindow{Start: w.Start, End: w.End}
			}
		}
		if next == nil {
			continue
		}
		out = append(out, HolidayPreset{
			Key:              def.Key,
			Name:             def.Name,
			Group:            def.Group,
			StartAt:          next.Start,
			EndAt:            next.End,
			DiscountRate:     holidayDefaultDiscountRate,
			AtmosphereEffect: def.Effect,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartAt.Before(out[j].StartAt) })
	return out
}
