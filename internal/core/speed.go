package core

import (
	"math"
	"slices"
	"sort"
)

const (
	SpeedRecentWindow = 300.0  // 5 min
	SpeedSpanWindow   = 3600.0 // 1 hour
	SpeedPendingLimit = 600.0  // 10 min
)

func medianFloat64(xs []float64) float64 {
	n := len(xs)
	if n == 0 {
		return 0
	}
	cp := slices.Clone(xs)
	slices.Sort(cp)
	return (cp[(n-1)/2] + cp[n/2]) / 2.0
}

func medianInt64(xs []int64) int64 {
	n := len(xs)
	if n == 0 {
		return 0
	}
	cp := slices.Clone(xs)
	slices.Sort(cp)
	return (cp[(n-1)/2] + cp[n/2]) / 2
}

type TimedRequest struct {
	ID          uint64
	Model       string
	IsFast      bool
	Start       float64
	End         float64
	Output      int
	IsSidechain bool
}

func (r TimedRequest) Duration() float64 {
	return r.End - r.Start
}

func (r TimedRequest) Rate() float64 {
	d := r.Duration()
	if d <= 0 {
		return 0
	}
	return float64(r.Output) / d
}

type PendingRequest struct {
	ID          string
	Model       string
	Start       float64
	IsFast      bool
	IsSidechain bool
}

type ModelSpeed struct {
	Model    string
	IsFast   bool
	Requests []TimedRequest
	Pending  []PendingRequest
}

func (m ModelSpeed) ID() string {
	if m.IsFast {
		return m.Model + "|fast"
	}
	return m.Model
}

func (m ModelSpeed) Title(zh bool) string {
	if m.IsFast {
		if zh {
			return m.Model + " 快速"
		}
		return m.Model + " Fast"
	}
	return m.Model
}

type SpeedLog struct {
	Requests    []TimedRequest
	Pending     []PendingRequest
	LastUntimed float64
}

func (l SpeedLog) Models(now float64) []ModelSpeed {
	groups := map[string]*ModelSpeed{}
	from := now - SpeedSpanWindow - SpeedRecentWindow
	startIdx := firstRequestAfter(l.Requests, from)
	for _, r := range l.Requests[startIdx:] {
		if r.End > now {
			break
		}
		id := r.Model
		if r.IsFast {
			id += "|fast"
		}
		g := groups[id]
		if g == nil {
			g = &ModelSpeed{Model: r.Model, IsFast: r.IsFast}
			groups[id] = g
		}
		g.Requests = append(g.Requests, r)
	}
	for _, p := range l.Pending {
		if p.Start > now || now-p.Start >= SpeedPendingLimit || p.Model == "" {
			continue
		}
		id, isFast := p.Model, p.IsFast
		if p.IsFast {
			id = p.Model + "|fast"
		} else if fastGrp := groups[p.Model+"|fast"]; fastGrp != nil {
			regGrp := groups[p.Model]
			if regGrp == nil || (len(fastGrp.Requests) > 0 && (len(regGrp.Requests) == 0 || fastGrp.Requests[len(fastGrp.Requests)-1].End > regGrp.Requests[len(regGrp.Requests)-1].End)) {
				id = p.Model + "|fast"
				isFast = true
			}
		}
		g := groups[id]
		if g == nil {
			g = &ModelSpeed{Model: p.Model, IsFast: isFast}
			groups[id] = g
		}
		g.Pending = append(g.Pending, p)
	}

	type ranked struct {
		m   ModelSpeed
		out int
	}
	list := make([]ranked, 0, len(groups))
	for _, g := range groups {
		sum := 0
		for _, r := range g.Requests {
			sum += r.Output
		}
		list = append(list, ranked{m: *g, out: sum})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].out != list[j].out {
			return list[i].out > list[j].out
		}
		return list[i].m.ID() < list[j].m.ID()
	})
	out := make([]ModelSpeed, len(list))
	for i, item := range list {
		out[i] = item.m
	}
	return out
}

// LatestActiveModel returns the model most recently active in the SpeedLog slice,
// preferring main-session (non-sidechain) completed/pending requests over sidechain subagents.
func LatestActiveModel(models []ModelSpeed) *ModelSpeed {
	if len(models) == 0 {
		return nil
	}
	bestMainIdx := -1
	bestMainTime := -1.0
	bestAnyIdx := -1
	bestAnyTime := -1.0

	consider := func(i int, t float64, sidechain bool) {
		if t > bestAnyTime {
			bestAnyTime = t
			bestAnyIdx = i
		}
		if !sidechain && t > bestMainTime {
			bestMainTime = t
			bestMainIdx = i
		}
	}

	for i, m := range models {
		for _, r := range m.Requests {
			consider(i, r.End, r.IsSidechain)
		}
		for _, p := range m.Pending {
			consider(i, p.Start, p.IsSidechain)
		}
	}
	if bestMainIdx >= 0 {
		return &models[bestMainIdx]
	}
	if bestAnyIdx >= 0 {
		return &models[bestAnyIdx]
	}
	return &models[0]
}

// LatestActiveModelID returns the ID of the most recently active model at now, or "".
func (l SpeedLog) LatestActiveModelID(now float64) string {
	if m := LatestActiveModel(l.Models(now)); m != nil {
		return m.ID()
	}
	return ""
}

type SpeedRate struct {
	Output     int
	Duration   float64
	Count      int
	MedianRate float64
}

func (r SpeedRate) TokensPerSecond() float64 {
	if r.MedianRate > 0 {
		return r.MedianRate
	}
	if r.Duration <= 0 {
		return 0
	}
	return float64(r.Output) / r.Duration
}

func ComputeSpeedRate(requests []TimedRequest, from, to float64) *SpeedRate {
	out := 0
	dur := 0.0
	cnt := 0
	var allRates, rankRates []float64
	i := firstRequestAfter(requests, from)
	for i < len(requests) && requests[i].End <= to {
		req := requests[i]
		out += req.Output
		d := req.Duration()
		dur += d
		cnt++
		if d >= 0.1 {
			rate := float64(req.Output) / d
			if rate > 0 && rate <= 10000 {
				allRates = append(allRates, rate)
				if req.Output >= 100 {
					rankRates = append(rankRates, rate)
				}
			}
		}
		i++
	}
	if cnt == 0 || dur <= 0 {
		return nil
	}
	chosen := rankRates
	if len(chosen) == 0 {
		chosen = allRates
	}
	return &SpeedRate{
		Output:     out,
		Duration:   dur,
		Count:      cnt,
		MedianRate: medianFloat64(chosen),
	}
}

type TrendPoint struct {
	T    float64
	Rate float64
}

func ComputeSpeedTrend(requests []TimedRequest, from, to float64) []TrendPoint {
	if to <= from {
		return nil
	}
	var pts []TrendPoint
	add := func(t float64) {
		if r := ComputeSpeedRate(requests, t-SpeedRecentWindow, t); r != nil {
			pts = append(pts, TrendPoint{T: t, Rate: r.TokensPerSecond()})
		}
	}
	add(from)
	last := from
	i := firstRequestAfter(requests, from)
	for i < len(requests) && requests[i].End < to {
		t := requests[i].End
		if t > last {
			add(t)
			last = t
		}
		i++
	}
	add(to)
	return pts
}

func SpeedCeiling(requests []TimedRequest) float64 {
	if len(requests) == 0 {
		return 150
	}
	rates := make([]float64, len(requests))
	for i, r := range requests {
		rates[i] = r.Rate()
	}
	sort.Float64s(rates)
	high := rates[int(float64(len(rates)-1)*0.95)]
	c := math.Ceil(high*1.15/50.0) * 50.0
	if c < 150 {
		return 150
	}
	return c
}

func SpeedGridline(ceiling float64) float64 {
	candidates := []float64{50, 100, 200, 300, 500, 1000, 2000}
	res := 50.0
	for _, v := range candidates {
		if v <= ceiling*0.75 {
			res = v
		}
	}
	return res
}

func firstRequestAfter(requests []TimedRequest, t float64) int {
	return sort.Search(len(requests), func(i int) bool { return requests[i].End > t })
}
