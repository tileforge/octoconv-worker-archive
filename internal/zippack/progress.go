package zippack

import "math/bits"

const (
	meterEmpty = iota
	meterNumber
	meterUnknown
)

type Meter struct {
	mode int
	last int
}

func Percent(m *Meter, processed, total int64, known bool) (*int, bool) {
	if m == nil || m.mode == meterUnknown {
		return nil, false
	}
	if !known || total < 0 {
		m.mode = meterUnknown
		return nil, true
	}
	n := cappedPercent(processed, total)
	if m.mode == meterNumber && n <= m.last {
		return nil, false
	}
	m.mode = meterNumber
	m.last = n
	value := n
	return &value, true
}

func cappedPercent(processed, total int64) int {
	if total <= 0 {
		return 0
	}
	if processed <= 0 {
		return 0
	}
	if processed >= total {
		return 99
	}
	hi, lo := bits.Mul64(uint64(processed), 100)
	n, _ := bits.Div64(hi, lo, uint64(total))
	if n > 99 {
		return 99
	}
	return int(n)
}
