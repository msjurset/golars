package dataframe

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"sync"

	"github.com/msjurset/golars/internal/array"
	"github.com/msjurset/golars/internal/dtype"
	"github.com/msjurset/golars/internal/series"
)

const (
	fastHashSeed = uint64(0x9E3779B97F4A7C15)
	fastHashM1   = uint64(0xBF58476D1CE4E5B9)
	fastHashM2   = uint64(0x94D049BB133111EB)
)

// hashUint64Fast mixes a uint64 into a well-distributed 64-bit hash.
func hashUint64Fast(x uint64) uint64 {
	x ^= x >> 30
	x *= fastHashM1
	x ^= x >> 27
	x *= fastHashM2
	x ^= x >> 31
	return x
}

// hashBytesFast hashes a byte slice using word-sized loads (much faster than
// byte-by-byte FNV-1a).
func hashBytesFast(b []byte) uint64 {
	n := len(b)
	h := fastHashSeed ^ uint64(n)*fastHashM1
	switch {
	case n == 0:
		return h
	case n <= 3:
		v := uint64(b[0]) | uint64(b[n>>1])<<8 | uint64(b[n-1])<<16
		h ^= v
		h *= fastHashM1
		return h ^ (h >> 29)
	case n <= 8:
		lo := uint64(binary.LittleEndian.Uint32(b[:4]))
		hi := uint64(binary.LittleEndian.Uint32(b[n-4:]))
		h ^= lo | (hi << 32)
		h *= fastHashM1
		return h ^ (h >> 29)
	default:
		i := 0
		for ; i+8 <= n; i += 8 {
			w := binary.LittleEndian.Uint64(b[i:])
			h ^= w
			h *= fastHashM1
			h ^= h >> 27
		}
		if i < n {
			w := binary.LittleEndian.Uint64(b[n-8:])
			h ^= w
			h *= fastHashM1
		}
		return h ^ (h >> 29)
	}
}

// strLocalHT is a compact open-addressing hash table specialized for StringArray
// keys (no nulls) within a single worker chunk.
type strLocalHT struct {
	slots     []htSlot
	mask      uint64
	firstRows []int32
	firstHash []uint64
}

func newStrLocalHT(initCap int) strLocalHT {
	size := uint64(64)
	for size < uint64(initCap)*2 {
		size <<= 1
	}
	slots := make([]htSlot, size)
	for i := range slots {
		slots[i].firstRow = htEmpty
	}
	return strLocalHT{
		slots:     slots,
		mask:      size - 1,
		firstRows: make([]int32, 0, 32),
		firstHash: make([]uint64, 0, 32),
	}
}

func (ht *strLocalHT) grow() {
	newSize := uint64(len(ht.slots)) * 2
	newSlots := make([]htSlot, newSize)
	for i := range newSlots {
		newSlots[i].firstRow = htEmpty
	}
	newMask := newSize - 1
	for _, s := range ht.slots {
		if s.firstRow == htEmpty {
			continue
		}
		slot := s.hash & newMask
		for newSlots[slot].firstRow != htEmpty {
			slot = (slot + 1) & newMask
		}
		newSlots[slot] = s
	}
	ht.slots = newSlots
	ht.mask = newMask
}

func (ht *strLocalHT) probe(data []byte, offsets []int32, rowIdx int, h uint64) int32 {
	rStart := offsets[rowIdx]
	rEnd := offsets[rowIdx+1]
	rBytes := data[rStart:rEnd]
	slot := h & ht.mask
	for {
		s := &ht.slots[slot]
		if s.firstRow == htEmpty {
			gid := int32(len(ht.firstRows))
			s.hash = h
			s.firstRow = int32(rowIdx)
			s.gid = gid
			ht.firstRows = append(ht.firstRows, int32(rowIdx))
			ht.firstHash = append(ht.firstHash, h)
			if len(ht.firstRows)*2 >= len(ht.slots) {
				ht.grow()
			}
			return gid
		}
		if s.hash == h {
			fr := s.firstRow
			if bytes.Equal(rBytes, data[offsets[fr]:offsets[fr+1]]) {
				return s.gid
			}
		}
		slot = (slot + 1) & ht.mask
	}
}

// groupBySingleStringFast groups a non-null StringArray, using parallel
// thread-local hash tables for large inputs.
func groupBySingleStringFast(sa *array.StringArray, n int) ([]int32, []int, int) {
	data := sa.Data()
	offsets := sa.Offsets()
	groupIDs := make([]int32, n)

	nWorkers := runtime.GOMAXPROCS(0)
	if n < 16384 || nWorkers <= 1 {
		ht := newStrLocalHT(32)
		for i := 0; i < n; i++ {
			b := data[offsets[i]:offsets[i+1]]
			h := hashBytesFast(b)
			groupIDs[i] = ht.probe(data, offsets, i, h)
		}
		firstRows := make([]int, len(ht.firstRows))
		for i, fr := range ht.firstRows {
			firstRows[i] = int(fr)
		}
		return groupIDs, firstRows, len(firstRows)
	}

	chunkSize := (n + nWorkers - 1) / nWorkers
	localHTs := make([]strLocalHT, nWorkers)

	var wg sync.WaitGroup
	for w := 0; w < nWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(wid, s, e int) {
			defer wg.Done()
			ht := newStrLocalHT(32)
			for i := s; i < e; i++ {
				b := data[offsets[i]:offsets[i+1]]
				h := hashBytesFast(b)
				groupIDs[i] = ht.probe(data, offsets, i, h)
			}
			localHTs[wid] = ht
		}(w, start, end)
	}
	wg.Wait()

	// Merge worker tables in chunk order to preserve exact first-occurrence order.
	globalHT := newStrLocalHT(len(localHTs[0].firstRows))
	remaps := make([][]int32, nWorkers)
	for w := 0; w < nWorkers; w++ {
		lht := &localHTs[w]
		if len(lht.firstRows) == 0 {
			continue
		}
		rm := make([]int32, len(lht.firstRows))
		identity := true
		for lgid, fr := range lht.firstRows {
			ggid := globalHT.probe(data, offsets, int(fr), lht.firstHash[lgid])
			rm[lgid] = ggid
			if ggid != int32(lgid) {
				identity = false
			}
		}
		if !identity {
			remaps[w] = rm
		}
	}

	// Parallel remap of groupIDs for workers whose local GIDs differ from global GIDs.
	for w := 0; w < nWorkers; w++ {
		if remaps[w] == nil {
			continue
		}
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		wg.Add(1)
		go func(s, e int, rm []int32) {
			defer wg.Done()
			for i := s; i < e; i++ {
				groupIDs[i] = rm[groupIDs[i]]
			}
		}(start, end, remaps[w])
	}
	wg.Wait()

	firstRows := make([]int, len(globalHT.firstRows))
	for i, fr := range globalHT.firstRows {
		firstRows[i] = int(fr)
	}
	return groupIDs, firstRows, len(firstRows)
}

// int64LocalHT is a compact open-addressing hash table specialized for non-null
// Int64 keys.
type int64Slot struct {
	key      int64
	firstRow int32
	gid      int32
}

type int64LocalHT struct {
	slots     []int64Slot
	mask      uint64
	firstRows []int32
	firstKeys []int64
}

func newInt64LocalHT(initCap int) int64LocalHT {
	size := uint64(64)
	for size < uint64(initCap)*2 {
		size <<= 1
	}
	slots := make([]int64Slot, size)
	for i := range slots {
		slots[i].firstRow = htEmpty
	}
	return int64LocalHT{
		slots:     slots,
		mask:      size - 1,
		firstRows: make([]int32, 0, 32),
		firstKeys: make([]int64, 0, 32),
	}
}

func (ht *int64LocalHT) grow() {
	newSize := uint64(len(ht.slots)) * 2
	newSlots := make([]int64Slot, newSize)
	for i := range newSlots {
		newSlots[i].firstRow = htEmpty
	}
	newMask := newSize - 1
	for _, s := range ht.slots {
		if s.firstRow == htEmpty {
			continue
		}
		slot := (uint64(s.key) * fastHashSeed) & newMask
		for newSlots[slot].firstRow != htEmpty {
			slot = (slot + 1) & newMask
		}
		newSlots[slot] = s
	}
	ht.slots = newSlots
	ht.mask = newMask
}

func (ht *int64LocalHT) probe(key int64, rowIdx int) int32 {
	slot := (uint64(key) * fastHashSeed) & ht.mask
	for {
		s := &ht.slots[slot]
		if s.firstRow == htEmpty {
			gid := int32(len(ht.firstRows))
			s.key = key
			s.firstRow = int32(rowIdx)
			s.gid = gid
			ht.firstRows = append(ht.firstRows, int32(rowIdx))
			ht.firstKeys = append(ht.firstKeys, key)
			if len(ht.firstRows)*2 >= len(ht.slots) {
				ht.grow()
			}
			return gid
		}
		if s.key == key {
			return s.gid
		}
		slot = (slot + 1) & ht.mask
	}
}

func groupBySingleInt64Fast(ta *array.TypedArray[int64], n int) ([]int32, []int, int) {
	vals := ta.Values()
	groupIDs := make([]int32, n)

	nWorkers := runtime.GOMAXPROCS(0)
	if n < 16384 || nWorkers <= 1 {
		ht := newInt64LocalHT(32)
		for i := 0; i < n; i++ {
			groupIDs[i] = ht.probe(vals[i], i)
		}
		firstRows := make([]int, len(ht.firstRows))
		for i, fr := range ht.firstRows {
			firstRows[i] = int(fr)
		}
		return groupIDs, firstRows, len(firstRows)
	}

	chunkSize := (n + nWorkers - 1) / nWorkers
	localHTs := make([]int64LocalHT, nWorkers)

	var wg sync.WaitGroup
	for w := 0; w < nWorkers; w++ {
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(wid, s, e int) {
			defer wg.Done()
			ht := newInt64LocalHT(32)
			for i := s; i < e; i++ {
				groupIDs[i] = ht.probe(vals[i], i)
			}
			localHTs[wid] = ht
		}(w, start, end)
	}
	wg.Wait()

	globalHT := newInt64LocalHT(len(localHTs[0].firstRows))
	remaps := make([][]int32, nWorkers)
	for w := 0; w < nWorkers; w++ {
		lht := &localHTs[w]
		if len(lht.firstRows) == 0 {
			continue
		}
		rm := make([]int32, len(lht.firstRows))
		identity := true
		for lgid, fr := range lht.firstRows {
			ggid := globalHT.probe(lht.firstKeys[lgid], int(fr))
			rm[lgid] = ggid
			if ggid != int32(lgid) {
				identity = false
			}
		}
		if !identity {
			remaps[w] = rm
		}
	}

	for w := 0; w < nWorkers; w++ {
		if remaps[w] == nil {
			continue
		}
		start := w * chunkSize
		end := start + chunkSize
		if end > n {
			end = n
		}
		wg.Add(1)
		go func(s, e int, rm []int32) {
			defer wg.Done()
			for i := s; i < e; i++ {
				groupIDs[i] = rm[groupIDs[i]]
			}
		}(start, end, remaps[w])
	}
	wg.Wait()

	firstRows := make([]int, len(globalHT.firstRows))
	for i, fr := range globalHT.firstRows {
		firstRows[i] = int(fr)
	}
	return groupIDs, firstRows, len(firstRows)
}

// applyGroupAggTypedParallel executes numeric group aggregation in parallel
// across chunks when nRows is large and nGroups fits comfortably in L2 cache.
func applyGroupAggTypedParallel[T array.Numeric](col *series.Series, groupIDs []int32, fn AggFunc, n int, name string) (*series.Series, error) {
	ta := col.Array().(*array.TypedArray[T])
	vals := ta.Values()
	nRows := len(vals)
	validity := ta.Validity()
	hasNulls := validity != nil

	nWorkers := runtime.GOMAXPROCS(0)
	// Use parallel thread-local accumulators when rows are large and per-worker
	// accumulator memory is small enough to stay cache-resident.
	if nRows >= 16384 && n > 0 && n <= 65536 && nWorkers > 1 {
		chunkSize := (nRows + nWorkers - 1) / nWorkers

		switch fn {
		case AggSum:
			if !hasNulls {
				partials := make([][]float64, nWorkers)
				var wg sync.WaitGroup
				for w := 0; w < nWorkers; w++ {
					start := w * chunkSize
					end := start + chunkSize
					if end > nRows {
						end = nRows
					}
					if start >= end {
						break
					}
					wg.Add(1)
					go func(wid, s, e int) {
						defer wg.Done()
						acc := make([]float64, n)
						for i := s; i < e; i++ {
							acc[groupIDs[i]] += float64(vals[i])
						}
						partials[wid] = acc
					}(w, start, end)
				}
				wg.Wait()
				data := partials[0]
				for w := 1; w < nWorkers; w++ {
					if partials[w] == nil {
						continue
					}
					p := partials[w]
					for g := 0; g < n; g++ {
						data[g] += p[g]
					}
				}
				return series.NewFloat64(name, data), nil
			}

		case AggMean:
			if !hasNulls {
				partSums := make([][]float64, nWorkers)
				partCnts := make([][]int32, nWorkers)
				var wg sync.WaitGroup
				for w := 0; w < nWorkers; w++ {
					start := w * chunkSize
					end := start + chunkSize
					if end > nRows {
						end = nRows
					}
					if start >= end {
						break
					}
					wg.Add(1)
					go func(wid, s, e int) {
						defer wg.Done()
						acc := make([]float64, n)
						cnt := make([]int32, n)
						for i := s; i < e; i++ {
							gid := groupIDs[i]
							acc[gid] += float64(vals[i])
							cnt[gid]++
						}
						partSums[wid] = acc
						partCnts[wid] = cnt
					}(w, start, end)
				}
				wg.Wait()
				data := partSums[0]
				cnts := partCnts[0]
				for w := 1; w < nWorkers; w++ {
					if partSums[w] == nil {
						continue
					}
					ps := partSums[w]
					pc := partCnts[w]
					for g := 0; g < n; g++ {
						data[g] += ps[g]
						cnts[g] += pc[g]
					}
				}
				for g := 0; g < n; g++ {
					if cnts[g] > 0 {
						data[g] /= float64(cnts[g])
					}
				}
				return series.NewFloat64(name, data), nil
			}

		case AggMin, AggMax:
			if !hasNulls {
				isMin := fn == AggMin
				partVals := make([][]float64, nWorkers)
				partInit := make([][]bool, nWorkers)
				var wg sync.WaitGroup
				for w := 0; w < nWorkers; w++ {
					start := w * chunkSize
					end := start + chunkSize
					if end > nRows {
						end = nRows
					}
					if start >= end {
						break
					}
					wg.Add(1)
					go func(wid, s, e int) {
						defer wg.Done()
						acc := make([]float64, n)
						init := make([]bool, n)
						if isMin {
							for i := s; i < e; i++ {
								gid := groupIDs[i]
								fv := float64(vals[i])
								if !init[gid] || fv < acc[gid] {
									acc[gid] = fv
									init[gid] = true
								}
							}
						} else {
							for i := s; i < e; i++ {
								gid := groupIDs[i]
								fv := float64(vals[i])
								if !init[gid] || fv > acc[gid] {
									acc[gid] = fv
									init[gid] = true
								}
							}
						}
						partVals[wid] = acc
						partInit[wid] = init
					}(w, start, end)
				}
				wg.Wait()
				data := partVals[0]
				inited := partInit[0]
				for w := 1; w < nWorkers; w++ {
					if partVals[w] == nil {
						continue
					}
					pv := partVals[w]
					pi := partInit[w]
					if isMin {
						for g := 0; g < n; g++ {
							if pi[g] && (!inited[g] || pv[g] < data[g]) {
								data[g] = pv[g]
								inited[g] = true
							}
						}
					} else {
						for g := 0; g < n; g++ {
							if pi[g] && (!inited[g] || pv[g] > data[g]) {
								data[g] = pv[g]
								inited[g] = true
							}
						}
					}
				}
				return series.NewFloat64(name, data), nil
			}
		}
	}

	return applyGroupAggTypedSerial[T](col, groupIDs, fn, n, name)
}

// Keep dtype import used if needed in future expansions.
var _ = dtype.Int64
