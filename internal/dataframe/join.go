package dataframe

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/msjurset/golars/internal/array"
	"github.com/msjurset/golars/internal/bitmap"
	"github.com/msjurset/golars/internal/dtype"
	"github.com/msjurset/golars/internal/pool"
	"github.com/msjurset/golars/internal/series"
)

// JoinType represents the type of join operation.
type JoinType int

// Join type constants.
const (
	InnerJoin JoinType = iota
	LeftJoin
	RightJoin
	FullJoin
	SemiJoin
	AntiJoin
	CrossJoin
)

// Join performs a join between this DataFrame and another on the given key columns.
func (df *DataFrame) Join(other *DataFrame, on []string, how JoinType) (*DataFrame, error) {
	return df.JoinOn(other, on, on, how)
}

// JoinOn performs a join with potentially different key column names in left and right.
func (df *DataFrame) JoinOn(other *DataFrame, leftOn, rightOn []string, how JoinType) (*DataFrame, error) {
	if len(leftOn) != len(rightOn) {
		return nil, fmt.Errorf("golars: join: left_on and right_on must have the same length")
	}
	if len(leftOn) == 0 && how != CrossJoin {
		return nil, fmt.Errorf("golars: join: must specify at least one join key")
	}

	// Validate columns exist
	for _, name := range leftOn {
		if !df.schema.Contains(name) {
			return nil, fmt.Errorf("golars: join: left column %q not found", name)
		}
	}
	for _, name := range rightOn {
		if !other.schema.Contains(name) {
			return nil, fmt.Errorf("golars: join: right column %q not found", name)
		}
	}

	if how == CrossJoin {
		return crossJoin(df, other)
	}

	// Fast path: single non-null Int64 join key on Inner/Left/Semi/Anti/Right/Full.
	if len(leftOn) == 1 {
		lCol, _ := df.Column(leftOn[0])
		rCol, _ := other.Column(rightOn[0])
		if lCol.DataType() == dtype.Int64 && rCol.DataType() == dtype.Int64 && !lCol.HasNulls() && !rCol.HasNulls() {
			lArr := lCol.Array().(*array.TypedArray[int64]).Values()
			rArr := rCol.Array().(*array.TypedArray[int64]).Values()
			leftIdx, rightIdx := joinInt64Fast(lArr, rArr, how)
			return buildJoinResult(df, other, leftOn, rightOn, leftIdx, rightIdx, how)
		}
	}

	// General path with flat open-addressing hash table + flat next-row chain.
	rightHashers := make([]colHasher, len(rightOn))
	for i, name := range rightOn {
		c, _ := other.Column(name)
		rightHashers[i] = newColHasher(c)
	}
	leftHashers := make([]colHasher, len(leftOn))
	for i, name := range leftOn {
		c, _ := df.Column(name)
		leftHashers[i] = newColHasher(c)
	}

	ht := buildGeneralJoinHT(rightHashers, other.height)
	leftIdx, rightIdx := probeGeneralJoinHT(ht, leftHashers, rightHashers, df.height, other.height, how)
	return buildJoinResult(df, other, leftOn, rightOn, leftIdx, rightIdx, how)
}

// ---------------------------------------------------------------------------
// Fast single-column Int64 flat open-addressing hash join
// ---------------------------------------------------------------------------

// joinInt64Slot uses 1-based row indices (0 = empty) so Go's zero-initialized
// slice needs no initialization pass.
type joinInt64Slot struct {
	key   int64
	first int32 // 1-based index of first right row (0 = empty)
	last  int32 // 1-based index of last right row
}

func nextJoinPow2(n int) uint64 {
	size := uint64(16)
	target := uint64(n) * 2
	for size < target {
		size <<= 1
	}
	return size
}

func joinInt64Fast(leftVals, rightVals []int64, how JoinType) ([]int32, []int32) {
	rLen := len(rightVals)
	lLen := len(leftVals)

	size := nextJoinPow2(rLen)
	mask := size - 1
	slots := make([]joinInt64Slot, size)
	next := make([]int32, rLen) // next[r] = 1-based index of next row with same key (0 = end)

	// Build phase
	for j, key := range rightVals {
		pos := (uint64(key) * fastHashSeed) & mask
		for {
			s := &slots[pos]
			if s.first == 0 {
				s.key = key
				s.first = int32(j + 1)
				s.last = int32(j + 1)
				break
			}
			if s.key == key {
				next[s.last-1] = int32(j + 1)
				s.last = int32(j + 1)
				break
			}
			pos = (pos + 1) & mask
		}
	}

	needRightMatched := how == RightJoin || how == FullJoin
	if !needRightMatched && (how == InnerJoin || how == LeftJoin) && lLen >= pool.DefaultThreshold {
		type chunkRes struct {
			l []int32
			r []int32
		}
		chunks := pool.ParallelCollect[chunkRes](lLen, pool.DefaultThreshold, func(start, end int) chunkRes {
			est := end - start
			if how == InnerJoin {
				est = est / 2
				if est < 16 {
					est = 16
				}
			}
			cl := make([]int32, 0, est)
			cr := make([]int32, 0, est)
			if how == InnerJoin {
				for i := start; i < end; i++ {
					key := leftVals[i]
					pos := (uint64(key) * fastHashSeed) & mask
					for {
						s := &slots[pos]
						if s.first == 0 {
							break
						}
						if s.key == key {
							cur := s.first
							for cur != 0 {
								cl = append(cl, int32(i))
								cr = append(cr, cur-1)
								cur = next[cur-1]
							}
							break
						}
						pos = (pos + 1) & mask
					}
				}
			} else {
				// LeftJoin
				for i := start; i < end; i++ {
					key := leftVals[i]
					pos := (uint64(key) * fastHashSeed) & mask
					found := false
					for {
						s := &slots[pos]
						if s.first == 0 {
							break
						}
						if s.key == key {
							found = true
							cur := s.first
							for cur != 0 {
								cl = append(cl, int32(i))
								cr = append(cr, cur-1)
								cur = next[cur-1]
							}
							break
						}
						pos = (pos + 1) & mask
					}
					if !found {
						cl = append(cl, int32(i))
						cr = append(cr, -1)
					}
				}
			}
			return chunkRes{l: cl, r: cr}
		})

		totalLen := 0
		for _, c := range chunks {
			totalLen += len(c.l)
		}
		leftIdx := make([]int32, totalLen)
		rightIdx := make([]int32, totalLen)
		off := 0
		for _, c := range chunks {
			copy(leftIdx[off:], c.l)
			copy(rightIdx[off:], c.r)
			off += len(c.l)
		}
		return leftIdx, rightIdx
	}

	leftIdx := make([]int32, 0, lLen)
	rightIdx := make([]int32, 0, lLen)
	var rightMatched []bool
	if needRightMatched {
		rightMatched = make([]bool, rLen)
	}

	for i, key := range leftVals {
		pos := (uint64(key) * fastHashSeed) & mask
		first := int32(0)
		for {
			s := &slots[pos]
			if s.first == 0 {
				break
			}
			if s.key == key {
				first = s.first
				break
			}
			pos = (pos + 1) & mask
		}

		switch how {
		case InnerJoin:
			for cur := first; cur != 0; cur = next[cur-1] {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, cur-1)
			}
		case LeftJoin:
			if first != 0 {
				for cur := first; cur != 0; cur = next[cur-1] {
					leftIdx = append(leftIdx, int32(i))
					rightIdx = append(rightIdx, cur-1)
				}
			} else {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		case RightJoin:
			for cur := first; cur != 0; cur = next[cur-1] {
				r := cur - 1
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, r)
				rightMatched[r] = true
			}
		case FullJoin:
			if first != 0 {
				for cur := first; cur != 0; cur = next[cur-1] {
					r := cur - 1
					leftIdx = append(leftIdx, int32(i))
					rightIdx = append(rightIdx, r)
					rightMatched[r] = true
				}
			} else {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		case SemiJoin:
			if first != 0 {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		case AntiJoin:
			if first == 0 {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		}
	}

	if needRightMatched {
		for j := 0; j < rLen; j++ {
			if !rightMatched[j] {
				leftIdx = append(leftIdx, -1)
				rightIdx = append(rightIdx, int32(j))
			}
		}
	}

	return leftIdx, rightIdx
}

// ---------------------------------------------------------------------------
// General flat open-addressing hash join (String, multi-key, nullable keys)
// ---------------------------------------------------------------------------

type joinGeneralSlot struct {
	hash  uint64
	first int32 // 1-based right row index (0 = empty)
	last  int32 // 1-based last right row index
}

type joinGeneralHT struct {
	slots []joinGeneralSlot
	mask  uint64
	next  []int32
}

func buildGeneralJoinHT(rightHashers []colHasher, rLen int) *joinGeneralHT {
	size := nextJoinPow2(rLen)
	mask := size - 1
	slots := make([]joinGeneralSlot, size)
	next := make([]int32, rLen)

	for j := 0; j < rLen; j++ {
		h := hashRowFast(rightHashers, j)
		pos := h & mask
		for {
			s := &slots[pos]
			if s.first == 0 {
				s.hash = h
				s.first = int32(j + 1)
				s.last = int32(j + 1)
				break
			}
			if s.hash == h && rowsEqual(rightHashers, j, int(s.first-1)) {
				next[s.last-1] = int32(j + 1)
				s.last = int32(j + 1)
				break
			}
			pos = (pos + 1) & mask
		}
	}
	return &joinGeneralHT{slots: slots, mask: mask, next: next}
}

func (ht *joinGeneralHT) lookup(lHashers, rHashers []colHasher, leftRow int) int32 {
	h := hashRowFast(lHashers, leftRow)
	pos := h & ht.mask
	for {
		s := &ht.slots[pos]
		if s.first == 0 {
			return 0
		}
		if s.hash == h && crossRowsEqual(lHashers, leftRow, rHashers, int(s.first-1)) {
			return s.first
		}
		pos = (pos + 1) & ht.mask
	}
}

func probeGeneralJoinHT(
	ht *joinGeneralHT,
	leftHashers, rightHashers []colHasher,
	lLen, rLen int,
	how JoinType,
) ([]int32, []int32) {
	needRightMatched := how == RightJoin || how == FullJoin
	next := ht.next

	if !needRightMatched && (how == InnerJoin || how == LeftJoin) && lLen >= pool.DefaultThreshold {
		type chunkRes struct {
			l []int32
			r []int32
		}
		chunks := pool.ParallelCollect[chunkRes](lLen, pool.DefaultThreshold, func(start, end int) chunkRes {
			cl := make([]int32, 0, end-start)
			cr := make([]int32, 0, end-start)
			for i := start; i < end; i++ {
				first := ht.lookup(leftHashers, rightHashers, i)
				if first != 0 {
					for cur := first; cur != 0; cur = next[cur-1] {
						cl = append(cl, int32(i))
						cr = append(cr, cur-1)
					}
				} else if how == LeftJoin {
					cl = append(cl, int32(i))
					cr = append(cr, -1)
				}
			}
			return chunkRes{l: cl, r: cr}
		})
		totalLen := 0
		for _, c := range chunks {
			totalLen += len(c.l)
		}
		leftIdx := make([]int32, totalLen)
		rightIdx := make([]int32, totalLen)
		off := 0
		for _, c := range chunks {
			copy(leftIdx[off:], c.l)
			copy(rightIdx[off:], c.r)
			off += len(c.l)
		}
		return leftIdx, rightIdx
	}

	leftIdx := make([]int32, 0, lLen)
	rightIdx := make([]int32, 0, lLen)
	var rightMatched []bool
	if needRightMatched {
		rightMatched = make([]bool, rLen)
	}

	for i := 0; i < lLen; i++ {
		first := ht.lookup(leftHashers, rightHashers, i)
		switch how {
		case InnerJoin:
			for cur := first; cur != 0; cur = next[cur-1] {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, cur-1)
			}
		case LeftJoin:
			if first != 0 {
				for cur := first; cur != 0; cur = next[cur-1] {
					leftIdx = append(leftIdx, int32(i))
					rightIdx = append(rightIdx, cur-1)
				}
			} else {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		case RightJoin:
			for cur := first; cur != 0; cur = next[cur-1] {
				r := cur - 1
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, r)
				rightMatched[r] = true
			}
		case FullJoin:
			if first != 0 {
				for cur := first; cur != 0; cur = next[cur-1] {
					r := cur - 1
					leftIdx = append(leftIdx, int32(i))
					rightIdx = append(rightIdx, r)
					rightMatched[r] = true
				}
			} else {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		case SemiJoin:
			if first != 0 {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		case AntiJoin:
			if first == 0 {
				leftIdx = append(leftIdx, int32(i))
				rightIdx = append(rightIdx, -1)
			}
		}
	}

	if needRightMatched {
		for j := 0; j < rLen; j++ {
			if !rightMatched[j] {
				leftIdx = append(leftIdx, -1)
				rightIdx = append(rightIdx, int32(j))
			}
		}
	}

	return leftIdx, rightIdx
}

// crossRowsEqual compares values of left row i against right row j
// across corresponding key columns (which may have different names/types).
func crossRowsEqual(lHashers []colHasher, leftRow int, rHashers []colHasher, rightRow int) bool {
	for k := range lHashers {
		lh := &lHashers[k]
		rh := &rHashers[k]

		lNull := lh.series.IsNull(leftRow)
		rNull := rh.series.IsNull(rightRow)
		if lNull != rNull {
			return false
		}
		if lNull {
			continue
		}

		switch lh.dt {
		case dtype.Int64, dtype.DateTime, dtype.Time, dtype.Duration:
			if lh.int64s != nil && rh.int64s != nil && lh.int64s.Value(leftRow) != rh.int64s.Value(rightRow) {
				return false
			}
		case dtype.Float64:
			if lh.float64s != nil && rh.float64s != nil && lh.float64s.Value(leftRow) != rh.float64s.Value(rightRow) {
				return false
			}
		case dtype.Int32, dtype.Date:
			if lh.int32s != nil && rh.int32s != nil && lh.int32s.Value(leftRow) != rh.int32s.Value(rightRow) {
				return false
			}
		case dtype.String:
			if lh.strings != nil && rh.strings != nil && !bytes.Equal(lh.strings.ValueBytes(leftRow), rh.strings.ValueBytes(rightRow)) {
				return false
			}
		case dtype.Boolean:
			if lh.booleans != nil && rh.booleans != nil && lh.booleans.Value(leftRow) != rh.booleans.Value(rightRow) {
				return false
			}
		default:
			lv, lok := lh.series.GetInt64(leftRow)
			rv, rok := rh.series.GetInt64(rightRow)
			if lok != rok || lv != rv {
				return false
			}
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Result building with zero-allocation typed column gather
// ---------------------------------------------------------------------------

func buildJoinResult(left, right *DataFrame, leftOn, rightOn []string, leftIdx, rightIdx []int32, how JoinType) (*DataFrame, error) {
	n := len(leftIdx)

	// For semi/anti joins, only return left columns
	if how == SemiJoin || how == AntiJoin {
		cols := make([]*series.Series, len(left.columns))
		for i, col := range left.columns {
			cols[i] = gatherColumn32(col, leftIdx, n, true)
		}
		return New(cols...)
	}

	leftKeySet := make(map[string]int, len(leftOn))
	rightKeySet := make(map[string]int, len(rightOn))
	for i, name := range leftOn {
		leftKeySet[name] = i
	}
	for i, name := range rightOn {
		rightKeySet[name] = i
	}

	needCoalesce := how == RightJoin || how == FullJoin
	leftHasNoNeg := how == InnerJoin || how == LeftJoin || how == CrossJoin
	rightHasNoNeg := how == InnerJoin || how == RightJoin || how == CrossJoin

	totalCols := len(left.columns) + len(right.columns)
	cols := make([]*series.Series, 0, totalCols)

	if n >= pool.DefaultThreshold {
		leftGathered := make([]*series.Series, len(left.columns))
		rightGathered := make([]*series.Series, len(right.columns))

		var wg sync.WaitGroup
		for i, col := range left.columns {
			wg.Add(1)
			go func(idx int, c *series.Series) {
				defer wg.Done()
				leftGathered[idx] = gatherColumn32(c, leftIdx, n, leftHasNoNeg)
			}(i, col)
		}
		for i, col := range right.columns {
			// Skip gathering right key columns when they won't be used.
			if !needCoalesce {
				if _, isKey := rightKeySet[col.Name()]; isKey {
					continue
				}
			}
			wg.Add(1)
			go func(idx int, c *series.Series) {
				defer wg.Done()
				rightGathered[idx] = gatherColumn32(c, rightIdx, n, rightHasNoNeg)
			}(i, col)
		}
		wg.Wait()

		for i, col := range left.columns {
			gathered := leftGathered[i]
			if needCoalesce {
				if keyIdx, ok := leftKeySet[col.Name()]; ok {
					rIdx := 0
					for ri, rc := range right.columns {
						if rc.Name() == rightOn[keyIdx] {
							rIdx = ri
							break
						}
					}
					gathered = coalesceColumns(gathered, rightGathered[rIdx])
				}
			}
			cols = append(cols, gathered)
		}

		for i, col := range right.columns {
			if _, isKey := rightKeySet[col.Name()]; isKey {
				continue
			}
			name := col.Name()
			if left.schema.Contains(name) {
				name = name + "_right"
			}
			cols = append(cols, rightGathered[i].Rename(name))
		}
	} else {
		for _, col := range left.columns {
			gathered := gatherColumn32(col, leftIdx, n, leftHasNoNeg)
			if needCoalesce {
				if keyIdx, ok := leftKeySet[col.Name()]; ok {
					rightKeyCol, _ := right.Column(rightOn[keyIdx])
					rightGatheredCol := gatherColumn32(rightKeyCol, rightIdx, n, rightHasNoNeg)
					gathered = coalesceColumns(gathered, rightGatheredCol)
				}
			}
			cols = append(cols, gathered)
		}

		for _, col := range right.columns {
			if _, isKey := rightKeySet[col.Name()]; isKey {
				continue
			}
			name := col.Name()
			if left.schema.Contains(name) {
				name = name + "_right"
			}
			gathered := gatherColumn32(col, rightIdx, n, rightHasNoNeg)
			cols = append(cols, gathered.Rename(name))
		}
	}

	return New(cols...)
}

func gatherColumn32(col *series.Series, indices []int32, n int, noNeg bool) *series.Series {
	switch col.DataType() {
	case dtype.Int64:
		return gatherTyped32[int64](col, indices, n, dtype.Int64, noNeg)
	case dtype.Float64:
		return gatherTyped32[float64](col, indices, n, dtype.Float64, noNeg)
	case dtype.Int32:
		return gatherTyped32[int32](col, indices, n, dtype.Int32, noNeg)
	case dtype.Float32:
		return gatherTyped32[float32](col, indices, n, dtype.Float32, noNeg)
	case dtype.String:
		return gatherString32(col, indices, n, noNeg)
	case dtype.Boolean:
		return gatherBool32(col, indices, n, noNeg)
	default:
		return gatherString32(col, indices, n, noNeg)
	}
}

func gatherTyped32[T any](col *series.Series, indices []int32, n int, dt dtype.DataType, noNeg bool) *series.Series {
	ta := col.Array().(*array.TypedArray[T])
	src := ta.Values()
	srcVal := ta.Validity()
	data := make([]T, n)

	if noNeg && srcVal == nil {
		for i, idx := range indices {
			data[i] = src[idx]
		}
		return series.New(col.Name(), array.NewTypedArray(data, dt, nil))
	}

	var validity *bitmap.Bitmap
	if srcVal == nil {
		for i, idx := range indices {
			if idx < 0 {
				if validity == nil {
					validity = bitmap.New(n)
				}
				validity.Clear(i)
				continue
			}
			data[i] = src[idx]
		}
	} else {
		for i, idx := range indices {
			if idx < 0 || !srcVal.IsSet(int(idx)) {
				if validity == nil {
					validity = bitmap.New(n)
				}
				validity.Clear(i)
				continue
			}
			data[i] = src[idx]
		}
	}
	return series.New(col.Name(), array.NewTypedArray(data, dt, validity))
}

func gatherString32(col *series.Series, indices []int32, n int, noNeg bool) *series.Series {
	sa, ok := col.Array().(*array.StringArray)
	if !ok {
		return series.NewString(col.Name(), make([]string, n))
	}
	srcData := sa.Data()
	srcOffs := sa.Offsets()
	srcVal := sa.Validity()

	// Pass 1: compute total byte size.
	totalBytes := 0
	if noNeg && srcVal == nil {
		for _, idx := range indices {
			totalBytes += int(srcOffs[idx+1] - srcOffs[idx])
		}
		outData := make([]byte, totalBytes)
		outOffs := make([]int32, n+1)
		pos := int32(0)
		for i, idx := range indices {
			s := srcOffs[idx]
			e := srcOffs[idx+1]
			ln := e - s
			if ln > 0 {
				copy(outData[pos:pos+ln], srcData[s:e])
				pos += ln
			}
			outOffs[i+1] = pos
		}
		return series.New(col.Name(), array.NewStringArrayFromBytes(outData, outOffs, nil))
	}

	for _, idx := range indices {
		if idx >= 0 && (srcVal == nil || srcVal.IsSet(int(idx))) {
			totalBytes += int(srcOffs[idx+1] - srcOffs[idx])
		}
	}
	outData := make([]byte, totalBytes)
	outOffs := make([]int32, n+1)
	var validity *bitmap.Bitmap
	pos := int32(0)
	for i, idx := range indices {
		if idx < 0 || (srcVal != nil && !srcVal.IsSet(int(idx))) {
			if validity == nil {
				validity = bitmap.New(n)
			}
			validity.Clear(i)
			outOffs[i+1] = pos
			continue
		}
		s := srcOffs[idx]
		e := srcOffs[idx+1]
		ln := e - s
		if ln > 0 {
			copy(outData[pos:pos+ln], srcData[s:e])
			pos += ln
		}
		outOffs[i+1] = pos
	}
	return series.New(col.Name(), array.NewStringArrayFromBytes(outData, outOffs, validity))
}

func gatherBool32(col *series.Series, indices []int32, n int, noNeg bool) *series.Series {
	ba := col.Array().(*array.BooleanArray)
	srcData := ba.DataBitmap()
	srcVal := ba.Validity()
	outData := bitmap.NewEmpty(n)

	if noNeg && srcVal == nil {
		for i, idx := range indices {
			if srcData.IsSet(int(idx)) {
				outData.Set(i)
			}
		}
		return series.New(col.Name(), array.NewBooleanArrayFromBitmap(outData, nil))
	}

	var validity *bitmap.Bitmap
	for i, idx := range indices {
		if idx < 0 || (srcVal != nil && !srcVal.IsSet(int(idx))) {
			if validity == nil {
				validity = bitmap.New(n)
			}
			validity.Clear(i)
			continue
		}
		if srcData.IsSet(int(idx)) {
			outData.Set(i)
		}
	}
	return series.New(col.Name(), array.NewBooleanArrayFromBitmap(outData, validity))
}

// coalesceColumns returns a series where nulls in a are filled from b.
func coalesceColumns(a, b *series.Series) *series.Series {
	n := a.Len()
	switch a.DataType() {
	case dtype.Int64:
		data := make([]int64, n)
		valid := make([]bool, n)
		for i := 0; i < n; i++ {
			if a.IsValid(i) {
				data[i], _ = a.GetInt64(i)
				valid[i] = true
			} else if b.IsValid(i) {
				data[i], _ = b.GetInt64(i)
				valid[i] = true
			}
		}
		return series.NewInt64WithValidity(a.Name(), data, valid)
	case dtype.Float64:
		data := make([]float64, n)
		valid := make([]bool, n)
		for i := 0; i < n; i++ {
			if a.IsValid(i) {
				data[i], _ = a.GetFloat64(i)
				valid[i] = true
			} else if b.IsValid(i) {
				data[i], _ = b.GetFloat64(i)
				valid[i] = true
			}
		}
		return series.NewFloat64WithValidity(a.Name(), data, valid)
	case dtype.String:
		data := make([]string, n)
		valid := make([]bool, n)
		for i := 0; i < n; i++ {
			if a.IsValid(i) {
				data[i], _ = a.GetString(i)
				valid[i] = true
			} else if b.IsValid(i) {
				data[i], _ = b.GetString(i)
				valid[i] = true
			}
		}
		return series.NewStringWithValidity(a.Name(), data, valid)
	case dtype.Boolean:
		data := make([]bool, n)
		valid := make([]bool, n)
		for i := 0; i < n; i++ {
			if a.IsValid(i) {
				data[i], _ = a.GetBool(i)
				valid[i] = true
			} else if b.IsValid(i) {
				data[i], _ = b.GetBool(i)
				valid[i] = true
			}
		}
		return series.NewBooleanWithValidity(a.Name(), data, valid)
	default:
		return a
	}
}

func crossJoin(left, right *DataFrame) (*DataFrame, error) {
	n := left.height * right.height
	leftIdx := make([]int32, 0, n)
	rightIdx := make([]int32, 0, n)
	for i := 0; i < left.height; i++ {
		for j := 0; j < right.height; j++ {
			leftIdx = append(leftIdx, int32(i))
			rightIdx = append(rightIdx, int32(j))
		}
	}
	return buildJoinResult(left, right, nil, nil, leftIdx, rightIdx, CrossJoin)
}
