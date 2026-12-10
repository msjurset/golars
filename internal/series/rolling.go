package series

import (
	"math"

	"github.com/msjurset/golars/internal/array"
	"github.com/msjurset/golars/internal/bitmap"
	"github.com/msjurset/golars/internal/dtype"
	"github.com/msjurset/golars/internal/pool"
)

// RollingMean computes the rolling mean with the given window size.
// Returns a Float64 Series. The first (window-1) values are null.
func (s *Series) RollingMean(window int) *Series {
	return s.rollingAgg(window, rollMean)
}

// RollingSum computes the rolling sum with the given window size.
// Returns a Float64 Series. The first (window-1) values are null.
func (s *Series) RollingSum(window int) *Series {
	return s.rollingAgg(window, rollSum)
}

// RollingMin computes the rolling minimum with the given window size.
// Returns a Float64 Series. The first (window-1) values are null.
func (s *Series) RollingMin(window int) *Series {
	return s.rollingAgg(window, rollMin)
}

// RollingMax computes the rolling maximum with the given window size.
// Returns a Float64 Series. The first (window-1) values are null.
func (s *Series) RollingMax(window int) *Series {
	return s.rollingAgg(window, rollMax)
}

// RollingStd computes the rolling standard deviation with the given window size.
// Returns a Float64 Series. The first (window-1) values are null.
func (s *Series) RollingStd(window int) *Series {
	return s.rollingAgg(window, rollStd)
}

type rollOp int

const (
	rollSum rollOp = iota
	rollMean
	rollMin
	rollMax
	rollStd
)

func (s *Series) rollingAgg(window int, op rollOp) *Series {
	length := s.Len()
	if window <= 0 || length == 0 {
		return NewFloat64(s.name, make([]float64, length))
	}

	hasNulls := s.HasNulls()

	// Zero-copy fast path for non-null Float64 rolling sum/mean.
	if !hasNulls && (op == rollSum || op == rollMean) && s.dtype == dtype.Float64 {
		ta := s.arr.(*array.TypedArray[float64])
		values := ta.Values()
		return rollingSumMeanNoNulls(s.name, values, window, op == rollMean)
	}

	values := s.toFloat64Values()
	if values == nil {
		return nil
	}

	if !hasNulls && (op == rollSum || op == rollMean) {
		return rollingSumMeanNoNulls(s.name, values, window, op == rollMean)
	}

	data := make([]float64, length)
	valid := make([]bool, length)

	// Build prefix null count for O(1) null-in-window queries.
	var nullPfx []int
	if hasNulls {
		nullPfx = make([]int, length+1)
		for i := 0; i < length; i++ {
			nullPfx[i+1] = nullPfx[i]
			if s.IsNull(i) {
				nullPfx[i+1]++
			}
		}
	}

	windowHasNull := func(start, end int) bool {
		if !hasNulls {
			return false
		}
		return nullPfx[end+1]-nullPfx[start] > 0
	}

	switch op {
	case rollSum, rollMean, rollStd:
		s.rollingSumMeanStd(window, op, values, data, valid, windowHasNull)
	case rollMin:
		s.rollingMinMax(window, true, values, data, valid, windowHasNull)
	case rollMax:
		s.rollingMinMax(window, false, values, data, valid, windowHasNull)
	}

	return NewFloat64WithValidity(s.name, data, valid)
}

// rollingSumMeanNoNulls computes rolling sum or mean on a non-null float64 slice
// using parallel per-chunk sliding windows with zero prefix-sum allocation and
// direct bitmap construction.
func rollingSumMeanNoNulls(name string, values []float64, window int, isMean bool) *Series {
	length := len(values)
	data := make([]float64, length)

	var validity *bitmap.Bitmap
	if window > 1 {
		validity = bitmap.New(length)
		clearEnd := window - 1
		if clearEnd > length {
			clearEnd = length
		}
		for i := 0; i < clearEnd; i++ {
			validity.Clear(i)
		}
	}

	count := length - window + 1
	if count <= 0 {
		return New(name, array.NewFloat64Array(data, validity))
	}

	invW := 1.0 / float64(window)

	pool.ParallelDo(count, 4096, func(start, end int) {
		// Compute initial window sum for output position start + window - 1.
		var sum float64
		for k := start; k < start+window; k++ {
			sum += values[k]
		}
		outIdx := start + window - 1
		if isMean {
			data[outIdx] = sum * invW
			for idx := start + 1; idx < end; idx++ {
				i := idx + window - 1
				sum += values[i] - values[idx-1]
				data[i] = sum * invW
			}
		} else {
			data[outIdx] = sum
			for idx := start + 1; idx < end; idx++ {
				i := idx + window - 1
				sum += values[i] - values[idx-1]
				data[i] = sum
			}
		}
	})

	return New(name, array.NewFloat64Array(data, validity))
}

// rollingSumMeanStd uses prefix sums for O(1) per-position computation and
// supports parallel output via pool.ParallelDo.
func (s *Series) rollingSumMeanStd(window int, op rollOp, values, data []float64, valid []bool, windowHasNull func(int, int) bool) {
	length := len(values)
	w := float64(window)

	// Build prefix sums. pfxSum[i] = sum of values[0..i-1].
	pfxSum := make([]float64, length+1)
	for i := 0; i < length; i++ {
		pfxSum[i+1] = pfxSum[i] + values[i]
	}

	// For Std, also build prefix sum of squares.
	var pfxSumSq []float64
	if op == rollStd {
		pfxSumSq = make([]float64, length+1)
		for i := 0; i < length; i++ {
			pfxSumSq[i+1] = pfxSumSq[i] + values[i]*values[i]
		}
	}

	count := length - window + 1
	if count <= 0 {
		return
	}

	compute := func(start, end int) {
		for idx := start; idx < end; idx++ {
			i := idx + window - 1 // position in output
			lo := i - window + 1
			if windowHasNull(lo, i) {
				continue
			}
			valid[i] = true
			sum := pfxSum[i+1] - pfxSum[lo]
			switch op {
			case rollSum:
				data[i] = sum
			case rollMean:
				data[i] = sum / w
			case rollStd:
				if window > 1 {
					sumSq := pfxSumSq[i+1] - pfxSumSq[lo]
					mean := sum / w
					variance := (sumSq - w*mean*mean) / (w - 1)
					if variance < 0 {
						variance = 0 // guard against floating-point noise
					}
					data[i] = math.Sqrt(variance)
				}
			}
		}
	}

	pool.ParallelDo(count, pool.DefaultThreshold, compute)
}

// rollingMinMax uses a monotonic deque for O(n) total computation.
func (s *Series) rollingMinMax(window int, isMin bool, values, data []float64, valid []bool, windowHasNull func(int, int) bool) {
	length := len(values)
	if window > length {
		return
	}

	deque := make([]int, 0, window)

	less := func(a, b float64) bool { return a < b }
	if !isMin {
		less = func(a, b float64) bool { return a > b }
	}

	for i := 0; i < length; i++ {
		for len(deque) > 0 && less(values[i], values[deque[len(deque)-1]]) {
			deque = deque[:len(deque)-1]
		}
		deque = append(deque, i)

		if deque[0] <= i-window {
			deque = deque[1:]
		}

		if i >= window-1 {
			lo := i - window + 1
			if windowHasNull(lo, i) {
				continue
			}
			valid[i] = true
			data[i] = values[deque[0]]
		}
	}
}

func (s *Series) toFloat64Values() []float64 {
	length := s.Len()

	switch s.dtype {
	case dtype.Float64:
		ta := s.arr.(*array.TypedArray[float64])
		if !s.HasNulls() {
			return ta.Values()
		}
		values := make([]float64, length)
		src := ta.Values()
		bm := ta.Validity()
		for i := 0; i < length; i++ {
			if bm.IsSet(i) {
				values[i] = src[i]
			}
		}
		return values
	case dtype.Int64:
		ta := s.arr.(*array.TypedArray[int64])
		src := ta.Values()
		bm := ta.Validity()
		values := make([]float64, length)
		if bm == nil {
			for i, v := range src {
				values[i] = float64(v)
			}
		} else {
			for i, v := range src {
				if bm.IsSet(i) {
					values[i] = float64(v)
				}
			}
		}
		return values
	default:
		return nil
	}
}
