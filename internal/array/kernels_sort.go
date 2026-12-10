package array

import (
	"bytes"
	"runtime"
	"sort"
	"sync"
)

// ArgSort returns the indices that would sort the array. Null values are
// placed at the end of the result regardless of sort direction.
//
// For numeric types, this dispatches to type-specific radix sort
// implementations for better performance on large arrays.
func ArgSort[T Ordered](a *TypedArray[T], descending bool) []int {
	// Try to dispatch to radix sort for numeric types.
	switch arr := any(a).(type) {
	case *TypedArray[int64]:
		return ArgSortInt64(arr, descending)
	case *TypedArray[int32]:
		return ArgSortInt32(arr, descending)
	case *TypedArray[int16]:
		return ArgSortInt16(arr, descending)
	case *TypedArray[int8]:
		return ArgSortInt8(arr, descending)
	case *TypedArray[uint64]:
		return ArgSortUint64(arr, descending)
	case *TypedArray[uint32]:
		return ArgSortUint32(arr, descending)
	case *TypedArray[uint16]:
		return ArgSortUint16(arr, descending)
	case *TypedArray[uint8]:
		return ArgSortUint8(arr, descending)
	case *TypedArray[float64]:
		return ArgSortFloat64(arr, descending)
	case *TypedArray[float32]:
		return ArgSortFloat32(arr, descending)
	}

	// Fallback: comparison-based sort for string and other types.
	n := a.Len()
	indices := make([]int, n)
	for i := range indices {
		indices[i] = i
	}

	vals := a.Values()
	hasNulls := a.Validity() != nil

	sort.SliceStable(indices, func(i, j int) bool {
		ii, jj := indices[i], indices[j]
		iNull := hasNulls && a.IsNull(ii)
		jNull := hasNulls && a.IsNull(jj)

		if iNull && jNull {
			return false
		}
		if iNull {
			return false // nulls to end
		}
		if jNull {
			return true // nulls to end
		}
		if descending {
			return vals[ii] > vals[jj]
		}
		return vals[ii] < vals[jj]
	})
	return indices
}

// ArgSortString returns the indices that would sort a StringArray.
// Null values are placed at the end. Uses MSD radix sort on the raw byte
// representation for large arrays, falling back to insertion sort for
// small buckets.
func ArgSortString(a *StringArray, descending bool) []int {
	n := a.Len()
	indices := make([]int, n)
	for i := range indices {
		indices[i] = i
	}

	validCount := n
	if a.Validity() != nil {
		validCount = partitionNulls(indices, a.Validity())
	}

	if validCount <= 1 {
		return indices
	}

	validIndices := indices[:validCount]
	offsets := a.offsets
	data := a.data

	// Check if already sorted (ascending).
	sorted := true
	for i := 1; i < len(validIndices); i++ {
		ai, bi := validIndices[i-1], validIndices[i]
		sa := data[offsets[ai]:offsets[ai+1]]
		sb := data[offsets[bi]:offsets[bi+1]]
		if bytes.Compare(sa, sb) > 0 {
			sorted = false
			break
		}
	}
	if sorted {
		if descending {
			reverseIndices(validIndices)
		}
		return indices
	}

	// Check if reverse-sorted.
	sorted = true
	for i := 1; i < len(validIndices); i++ {
		ai, bi := validIndices[i-1], validIndices[i]
		sa := data[offsets[ai]:offsets[ai+1]]
		sb := data[offsets[bi]:offsets[bi+1]]
		if bytes.Compare(sa, sb) < 0 {
			sorted = false
			break
		}
	}
	if sorted {
		if !descending {
			reverseIndices(validIndices)
		}
		return indices
	}

	// MSD radix sort on raw bytes.
	buf := make([]int, len(validIndices))
	if len(validIndices) >= 16384 && runtime.GOMAXPROCS(0) > 1 {
		parallelMSDRadixSortString(validIndices, buf, data, offsets, descending)
	} else {
		msdRadixSortString(validIndices, buf, data, offsets, 0, descending)
	}
	return indices
}

// parallelMSDRadixSortString parallelizes the top-level counting pass, scatter,
// and per-bucket recursion of MSD string radix sort.
func parallelMSDRadixSortString(indices, buf []int, data []byte, offsets []int32, descending bool) {
	n := len(indices)
	nWorkers := runtime.GOMAXPROCS(0)
	chunkSize := (n + nWorkers - 1) / nWorkers

	counts := make([][257]int, nWorkers)
	var wg sync.WaitGroup
	for w := 0; w < nWorkers; w++ {
		s := w * chunkSize
		e := s + chunkSize
		if e > n {
			e = n
		}
		if s >= e {
			break
		}
		wg.Add(1)
		go func(wid, start, end int) {
			defer wg.Done()
			var c [257]int
			for i := start; i < end; i++ {
				idx := indices[i]
				if offsets[idx+1] == offsets[idx] {
					c[0]++
				} else {
					c[int(data[offsets[idx]])+1]++
				}
			}
			counts[wid] = c
		}(w, s, e)
	}
	wg.Wait()

	var totalCount [257]int
	for w := 0; w < nWorkers; w++ {
		for b := 0; b < 257; b++ {
			totalCount[b] += counts[w][b]
		}
	}

	var starts [257]int
	workerPos := make([][257]int, nWorkers)
	cur := 0
	if !descending {
		for b := 0; b < 257; b++ {
			starts[b] = cur
			for w := 0; w < nWorkers; w++ {
				workerPos[w][b] = cur
				cur += counts[w][b]
			}
		}
	} else {
		for b := 256; b >= 1; b-- {
			starts[b] = cur
			for w := 0; w < nWorkers; w++ {
				workerPos[w][b] = cur
				cur += counts[w][b]
			}
		}
		starts[0] = cur
		for w := 0; w < nWorkers; w++ {
			workerPos[w][0] = cur
			cur += counts[w][0]
		}
	}

	// Parallel stable scatter into buf.
	for w := 0; w < nWorkers; w++ {
		s := w * chunkSize
		e := s + chunkSize
		if e > n {
			e = n
		}
		if s >= e {
			break
		}
		wg.Add(1)
		go func(wid, start, end int) {
			defer wg.Done()
			pos := workerPos[wid]
			for i := start; i < end; i++ {
				idx := indices[i]
				var bucket int
				if offsets[idx+1] == offsets[idx] {
					bucket = 0
				} else {
					bucket = int(data[offsets[idx]]) + 1
				}
				buf[pos[bucket]] = idx
				pos[bucket]++
			}
		}(w, s, e)
	}
	wg.Wait()

	// Parallel copy back into indices.
	for w := 0; w < nWorkers; w++ {
		s := w * chunkSize
		e := s + chunkSize
		if e > n {
			e = n
		}
		if s >= e {
			break
		}
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			copy(indices[start:end], buf[start:end])
		}(s, e)
	}
	wg.Wait()

	// Recurse on non-trivial buckets in parallel.
	for b := 1; b < 257; b++ {
		c := totalCount[b]
		if c <= 1 {
			continue
		}
		off := starts[b]
		wg.Add(1)
		go func(start, length int) {
			defer wg.Done()
			msdRadixSortString(indices[start:start+length], buf[start:start+length], data, offsets, 1, descending)
		}(off, c)
	}
	wg.Wait()
}

// msdStringInsertionThreshold is the bucket size below which we fall back
// to insertion sort. Kept small to minimise comparison-sort overhead while
// avoiding excessive recursion for tiny buckets.
const msdStringInsertionThreshold = 32

// msdRadixSortString performs a stable MSD radix sort on indices into a
// StringArray. At each recursion level it examines the byte at position
// `depth` in each string. Bucket 0 holds strings that have ended (length
// <= depth); buckets 1-256 hold strings whose byte at `depth` is b (placed
// into bucket b+1). A counting-sort scatter into buf keeps the sort stable,
// then each non-trivial bucket is recursed on depth+1.
func msdRadixSortString(indices, buf []int, data []byte, offsets []int32, depth int, descending bool) {
	n := len(indices)
	if n <= 1 {
		return
	}

	// Small bucket: insertion sort with bytes.Compare.
	if n <= msdStringInsertionThreshold {
		msdStringInsertionSort(indices, data, offsets, descending)
		return
	}

	// Skip shared prefixes without scattering or copying.
	for {
		// 257 buckets: 0 = string ended, 1..256 = byte value + 1.
		var count [257]int
		for _, idx := range indices {
			slen := int(offsets[idx+1] - offsets[idx])
			if slen <= depth {
				count[0]++
			} else {
				b := data[offsets[idx]+int32(depth)]
				count[int(b)+1]++
			}
		}

		// If all strings have ended at this depth, they are all identical.
		if count[0] == n {
			return
		}
		// If all strings share the exact same byte at this depth, advance depth without scattering.
		singleBucket := false
		for b := 1; b < 257; b++ {
			if count[b] == n {
				singleBucket = true
				break
			}
		}
		if singleBucket {
			depth++
			continue
		}

		// Compute prefix sums.
		var starts [257]int
		if !descending {
			total := 0
			for i := 0; i < 257; i++ {
				starts[i] = total
				total += count[i]
			}
		} else {
			total := 0
			for i := 256; i >= 1; i-- {
				starts[i] = total
				total += count[i]
			}
			starts[0] = total
		}

		// Scatter (stable: iterate indices in order).
		pos := starts
		for _, idx := range indices {
			slen := int(offsets[idx+1] - offsets[idx])
			var bucket int
			if slen <= depth {
				bucket = 0
			} else {
				bucket = int(data[offsets[idx]+int32(depth)]) + 1
			}
			buf[pos[bucket]] = idx
			pos[bucket]++
		}

		copy(indices, buf[:n])

		if !descending {
			offset := count[0]
			for b := 1; b < 257; b++ {
				c := count[b]
				if c > 1 {
					msdRadixSortString(indices[offset:offset+c], buf[offset:offset+c], data, offsets, depth+1, descending)
				}
				offset += c
			}
		} else {
			offset := 0
			for b := 256; b >= 1; b-- {
				c := count[b]
				if c > 1 {
					msdRadixSortString(indices[offset:offset+c], buf[offset:offset+c], data, offsets, depth+1, descending)
				}
				offset += c
			}
		}
		return
	}
}

// msdStringInsertionSort performs a stable insertion sort on a small slice
// of string indices, comparing via the underlying byte data.
func msdStringInsertionSort(indices []int, data []byte, offsets []int32, descending bool) {
	n := len(indices)
	for i := 1; i < n; i++ {
		key := indices[i]
		keyStart := offsets[key]
		keyEnd := offsets[key+1]
		keyBytes := data[keyStart:keyEnd]
		j := i - 1
		for j >= 0 {
			oj := indices[j]
			ojBytes := data[offsets[oj]:offsets[oj+1]]
			cmp := bytes.Compare(ojBytes, keyBytes)
			if descending {
				if cmp >= 0 {
					break
				}
			} else {
				if cmp <= 0 {
					break
				}
			}
			indices[j+1] = indices[j]
			j--
		}
		indices[j+1] = key
	}
}

// ArgMin returns the index of the minimum non-null value. The second return
// value is false if the array is empty or all null.
func ArgMin[T Ordered](a *TypedArray[T]) (int, bool) {
	n := a.Len()
	bestIdx := -1
	var bestVal T
	vals := a.Values()
	for i := 0; i < n; i++ {
		if a.IsValid(i) {
			v := vals[i]
			if bestIdx == -1 || v < bestVal {
				bestIdx = i
				bestVal = v
			}
		}
	}
	if bestIdx == -1 {
		return 0, false
	}
	return bestIdx, true
}

// ArgMax returns the index of the maximum non-null value. The second return
// value is false if the array is empty or all null.
func ArgMax[T Ordered](a *TypedArray[T]) (int, bool) {
	n := a.Len()
	bestIdx := -1
	var bestVal T
	vals := a.Values()
	for i := 0; i < n; i++ {
		if a.IsValid(i) {
			v := vals[i]
			if bestIdx == -1 || v > bestVal {
				bestIdx = i
				bestVal = v
			}
		}
	}
	if bestIdx == -1 {
		return 0, false
	}
	return bestIdx, true
}
