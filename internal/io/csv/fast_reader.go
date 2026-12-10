package csv

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/msjurset/golars/internal/array"
	"github.com/msjurset/golars/internal/bitmap"
	"github.com/msjurset/golars/internal/dtype"
	"github.com/msjurset/golars/internal/series"
)

var errFastFallback = errors.New("csv fast reader fallback")

// readAllSized reads all bytes from r, avoiding repeated slice growth when r
// exposes its remaining size (e.g. *bytes.Reader, *bytes.Buffer, *os.File).
func readAllSized(r io.Reader) ([]byte, error) {
	switch v := r.(type) {
	case *bytes.Buffer:
		// Zero-copy view of remaining unread bytes; caller does not mutate rawBytes.
		b := v.Bytes()
		v.Reset()
		return b, nil
	case *bytes.Reader:
		n := v.Len()
		buf := make([]byte, n)
		read, err := io.ReadFull(v, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, err
		}
		return buf[:read], nil
	case *strings.Reader:
		n := v.Len()
		buf := make([]byte, n)
		read, err := io.ReadFull(v, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, err
		}
		return buf[:read], nil
	case *os.File:
		if fi, err := v.Stat(); err == nil && fi.Mode().IsRegular() {
			if cur, err := v.Seek(0, io.SeekCurrent); err == nil {
				rem := fi.Size() - cur
				if rem >= 0 && rem < 1<<31 {
					buf := make([]byte, rem)
					n, err := io.ReadFull(v, buf)
					if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
						return nil, err
					}
					return buf[:n], nil
				}
			}
		}
	}
	return io.ReadAll(r)
}

// Exact powers of 10 representable in IEEE-754 float64 (up to 10^22).
var pow10Table = [23]float64{
	1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10,
	1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22,
}

type fastNullMatcher struct {
	matchEmpty bool
	firstByte  [256]bool
	nonEmpty   [][]byte
}

func newFastNullMatcher(nullValues []string) fastNullMatcher {
	var m fastNullMatcher
	for _, nv := range nullValues {
		if len(nv) == 0 {
			m.matchEmpty = true
		} else {
			b := []byte(nv)
			m.firstByte[b[0]] = true
			m.nonEmpty = append(m.nonEmpty, b)
		}
	}
	return m
}

func (m *fastNullMatcher) isNull(b []byte) bool {
	if len(b) == 0 {
		return m.matchEmpty
	}
	if !m.firstByte[b[0]] {
		return false
	}
	for _, nv := range m.nonEmpty {
		if bytes.Equal(b, nv) {
			return true
		}
	}
	return false
}

func trimSpaceBytesFast(b []byte) []byte {
	n := len(b)
	if n == 0 {
		return b
	}
	if b[0] > ' ' && b[n-1] > ' ' {
		return b
	}
	start := 0
	for start < n && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r') {
		start++
	}
	end := n
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r') {
		end--
	}
	return b[start:end]
}

// parseInt64Fast parses a base-10 signed integer directly from bytes.
func parseInt64Fast(b []byte) (int64, bool) {
	n := len(b)
	if n == 0 {
		return 0, false
	}
	i := 0
	neg := false
	if b[0] == '-' {
		neg = true
		i = 1
	} else if b[0] == '+' {
		i = 1
	}
	if i >= n {
		return 0, false
	}
	// Up to 18 digits cannot overflow int64.
	if n-i <= 18 {
		var v int64
		for ; i < n; i++ {
			d := b[i] - '0'
			if d > 9 {
				return 0, false
			}
			v = v*10 + int64(d)
		}
		if neg {
			return -v, true
		}
		return v, true
	}
	v, err := strconv.ParseInt(unsafe.String(unsafe.SliceData(b), len(b)), 10, 64)
	return v, err == nil
}

// parseFloat64Fast parses standard decimal floats directly from bytes using
// exact IEEE-754 arithmetic for up to 15 significant digits, falling back to
// strconv.ParseFloat for scientific notation or longer mantissas.
func parseFloat64Fast(b []byte) (float64, bool) {
	n := len(b)
	if n == 0 {
		return 0, false
	}
	i := 0
	neg := false
	if b[0] == '-' {
		neg = true
		i = 1
	} else if b[0] == '+' {
		i = 1
	}
	if i >= n {
		return 0, false
	}

	var mantissa uint64
	digits := 0
	fracDigits := 0
	seenDot := false
	startIdx := i

	for ; i < n; i++ {
		c := b[i]
		if c >= '0' && c <= '9' {
			if digits < 15 {
				mantissa = mantissa*10 + uint64(c-'0')
				digits++
				if seenDot {
					fracDigits++
				}
			} else {
				// >15 digits: fall back to strconv for exact rounding (zero-alloc string view)
				f, err := strconv.ParseFloat(unsafe.String(unsafe.SliceData(b), len(b)), 64)
				return f, err == nil
			}
		} else if c == '.' && !seenDot {
			seenDot = true
		} else {
			// Scientific notation, Inf, NaN, or invalid
			f, err := strconv.ParseFloat(unsafe.String(unsafe.SliceData(b), len(b)), 64)
			return f, err == nil
		}
	}

	if digits == 0 || (seenDot && n-startIdx == 1) {
		return 0, false
	}

	f := float64(mantissa)
	if fracDigits > 0 {
		f /= pow10Table[fracDigits]
	}
	if neg {
		f = -f
	}
	return f, true
}

func parseBoolFast(b []byte) (bool, bool) {
	switch len(b) {
	case 1:
		if b[0] == '1' {
			return true, true
		}
		if b[0] == '0' {
			return false, true
		}
	case 4:
		if (b[0] == 't' || b[0] == 'T') &&
			(b[1] == 'r' || b[1] == 'R') &&
			(b[2] == 'u' || b[2] == 'U') &&
			(b[3] == 'e' || b[3] == 'E') {
			return true, true
		}
	case 5:
		if (b[0] == 'f' || b[0] == 'F') &&
			(b[1] == 'a' || b[1] == 'A') &&
			(b[2] == 'l' || b[2] == 'L') &&
			(b[3] == 's' || b[3] == 'S') &&
			(b[4] == 'e' || b[4] == 'E') {
			return false, true
		}
	}
	return false, false
}

// colChunkBuf holds one worker's parsed typed column data.
type colChunkBuf struct {
	dt       dtype.DataType
	int64s   []int64
	float64s []float64
	bools    []byte
	strData  []byte
	strOffs  []int32
	nulls    []int32 // row indices within this chunk that are null
}

type chunkParsed struct {
	cols  []colChunkBuf
	nRows int
	err   error
}

// fastReadASCII performs direct typed parallel CSV parsing directly on rawBytes
// without intermediate [][]string allocations. Returns errFastFallback if an
// unexpected type promotion or edge case requires the general reader.
func fastReadASCII(rawBytes []byte, options ReadOptions) ([]*series.Series, error) {
	if options.Separator >= utf8.RuneSelf || options.Quote >= utf8.RuneSelf || options.CommentChar >= utf8.RuneSelf {
		return nil, errFastFallback
	}
	if options.Ctx != nil {
		return nil, errFastFallback
	}

	sep := byte(options.Separator)
	quote := byte(options.Quote)
	comment := byte(options.CommentChar)

	pos := 0
	nextLineBytes := func() ([]byte, bool) {
		if pos >= len(rawBytes) {
			return nil, false
		}
		nlIdx := bytes.IndexByte(rawBytes[pos:], '\n')
		var line []byte
		if nlIdx < 0 {
			line = rawBytes[pos:]
			pos = len(rawBytes)
		} else {
			line = rawBytes[pos : pos+nlIdx]
			pos += nlIdx + 1
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		return line, true
	}

	// Skip initial rows.
	for i := 0; i < options.SkipRows; i++ {
		if _, ok := nextLineBytes(); !ok {
			return nil, fmt.Errorf("golars: csv: not enough rows to skip")
		}
	}

	// Read header.
	var colNames []string
	if options.HasHeader {
		headerLine, ok := nextLineBytes()
		if !ok {
			return nil, fmt.Errorf("golars: csv: empty CSV")
		}
		colNames = parseLineASCII(string(headerLine), sep, quote)
	}

	// Skip rows after header.
	for i := 0; i < options.SkipRowsAfterHdr; i++ {
		if _, ok := nextLineBytes(); !ok {
			break
		}
	}

	// Determine selected column indices.
	var colIndices []int
	if options.Columns != nil && options.HasHeader {
		nameToIdx := make(map[string]int, len(colNames))
		for i, name := range colNames {
			nameToIdx[name] = i
		}
		colIndices = make([]int, 0, len(options.Columns))
		for _, name := range options.Columns {
			idx, ok := nameToIdx[name]
			if !ok {
				return nil, fmt.Errorf("golars: csv: column %q not found", name)
			}
			colIndices = append(colIndices, idx)
		}
		filteredNames := make([]string, len(colIndices))
		for i, idx := range colIndices {
			filteredNames[i] = colNames[idx]
		}
		colNames = filteredNames
	}

	dataStart := pos
	numCols := len(colNames)

	// If no header, peek first non-empty non-comment line to determine numCols.
	if numCols == 0 {
		scanPos := dataStart
		for scanPos < len(rawBytes) {
			nlIdx := bytes.IndexByte(rawBytes[scanPos:], '\n')
			var line []byte
			if nlIdx < 0 {
				line = rawBytes[scanPos:]
				scanPos = len(rawBytes)
			} else {
				line = rawBytes[scanPos : scanPos+nlIdx]
				scanPos += nlIdx + 1
			}
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) == 0 || (comment != 0 && line[0] == comment) {
				continue
			}
			fields := parseLineASCII(string(line), sep, quote)
			numCols = len(fields)
			break
		}
		if numCols == 0 {
			return []*series.Series{}, nil
		}
		colNames = make([]string, numCols)
		for i := range colNames {
			colNames[i] = fmt.Sprintf("column_%d", i)
		}
	}

	nullMatcher := newFastNullMatcher(options.NullValues)

	// Infer column types from first InferSchemaLen data rows.
	sampleLimit := options.InferSchemaLen
	if sampleLimit <= 0 {
		sampleLimit = 100
	}
	if options.NRows > 0 && options.NRows < sampleLimit {
		sampleLimit = options.NRows
	}

	canBool := make([]bool, numCols)
	canInt := make([]bool, numCols)
	canFloat := make([]bool, numCols)
	seenNonNull := make([]bool, numCols)
	forced := make([]bool, numCols)
	colTypes := make([]dtype.DataType, numCols)

	for i := 0; i < numCols; i++ {
		if options.Dtypes != nil {
			if dt, ok := options.Dtypes[colNames[i]]; ok {
				colTypes[i] = dt
				forced[i] = true
				continue
			}
		}
		canBool[i] = true
		canInt[i] = true
		canFloat[i] = true
	}

	// Build mapping from raw field index to output column index.
	maxRawCol := numCols
	var colMap []int // rawCol -> outCol (-1 if skipped); nil if 1:1
	if colIndices != nil {
		for _, idx := range colIndices {
			if idx+1 > maxRawCol {
				maxRawCol = idx + 1
			}
		}
		colMap = make([]int, maxRawCol)
		for i := range colMap {
			colMap[i] = -1
		}
		// Check for duplicate column selections; fall back if any.
		for ci, rawIdx := range colIndices {
			if colMap[rawIdx] != -1 {
				return nil, errFastFallback
			}
			colMap[rawIdx] = ci
		}
	}

	// Sample rows for type inference.
	{
		scanPos := dataStart
		sampled := 0
		var fieldBuf [][]byte
		for scanPos < len(rawBytes) && sampled < sampleLimit {
			nlIdx := bytes.IndexByte(rawBytes[scanPos:], '\n')
			var line []byte
			if nlIdx < 0 {
				line = rawBytes[scanPos:]
				scanPos = len(rawBytes)
			} else {
				line = rawBytes[scanPos : scanPos+nlIdx]
				scanPos += nlIdx + 1
			}
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) == 0 || (comment != 0 && line[0] == comment) {
				continue
			}
			fieldBuf = splitLineBytes(line, sep, quote, fieldBuf[:0])
			for ci := 0; ci < numCols; ci++ {
				if forced[ci] || (!canBool[ci] && !canInt[ci] && !canFloat[ci]) {
					continue
				}
				rawIdx := ci
				if colIndices != nil {
					rawIdx = colIndices[ci]
				}
				var f []byte
				if rawIdx < len(fieldBuf) {
					f = trimSpaceBytesFast(unquoteBytesSample(fieldBuf[rawIdx], quote))
				}
				if nullMatcher.isNull(f) {
					continue
				}
				seenNonNull[ci] = true
				if canBool[ci] {
					if _, ok := parseBoolFast(f); !ok {
						canBool[ci] = false
					}
				}
				if canInt[ci] {
					if _, ok := parseInt64Fast(f); !ok {
						canInt[ci] = false
					}
				}
				if canFloat[ci] {
					if _, ok := parseFloat64Fast(f); !ok {
						canFloat[ci] = false
					}
				}
			}
			sampled++
		}
	}

	for i := 0; i < numCols; i++ {
		if forced[i] {
			continue
		}
		switch {
		case !seenNonNull[i]:
			colTypes[i] = dtype.String
		case canBool[i]:
			colTypes[i] = dtype.Boolean
		case canInt[i]:
			colTypes[i] = dtype.Int64
		case canFloat[i]:
			colTypes[i] = dtype.Float64
		default:
			colTypes[i] = dtype.String
		}
	}

	dataBytes := rawBytes[dataStart:]
	if len(dataBytes) == 0 {
		result := make([]*series.Series, numCols)
		for i := 0; i < numCols; i++ {
			result[i] = emptySeriesForType(colNames[i], colTypes[i])
		}
		return result, nil
	}

	// Partition dataBytes across workers on newline boundaries.
	nWorkers := runtime.GOMAXPROCS(0)
	if options.NRows > 0 || len(dataBytes) < 8192 || nWorkers < 1 {
		nWorkers = 1
	}

	type byteRange struct{ start, end int }
	ranges := make([]byteRange, 0, nWorkers)
	if nWorkers == 1 {
		ranges = append(ranges, byteRange{0, len(dataBytes)})
	} else {
		chunkBytes := len(dataBytes) / nWorkers
		cur := 0
		for w := 0; w < nWorkers && cur < len(dataBytes); w++ {
			if w == nWorkers-1 {
				ranges = append(ranges, byteRange{cur, len(dataBytes)})
				break
			}
			target := cur + chunkBytes
			if target >= len(dataBytes) {
				ranges = append(ranges, byteRange{cur, len(dataBytes)})
				break
			}
			nl := bytes.IndexByte(dataBytes[target:], '\n')
			if nl < 0 {
				ranges = append(ranges, byteRange{cur, len(dataBytes)})
				break
			}
			end := target + nl + 1
			ranges = append(ranges, byteRange{cur, end})
			cur = end
		}
	}

	// Estimate average bytes per row from first line for pre-allocation.
	estBytesPerRow := 32
	if firstNL := bytes.IndexByte(dataBytes, '\n'); firstNL > 0 {
		estBytesPerRow = firstNL + 1
	}

	chunks := make([]chunkParsed, len(ranges))
	var wg sync.WaitGroup
	for wi, r := range ranges {
		if len(ranges) == 1 {
			chunks[0] = parseTypedChunk(dataBytes[r.start:r.end], colTypes, forced, colMap, numCols, sep, quote, comment, &nullMatcher, options.NRows, estBytesPerRow)
		} else {
			wg.Add(1)
			go func(idx int, br byteRange) {
				defer wg.Done()
				chunks[idx] = parseTypedChunk(dataBytes[br.start:br.end], colTypes, forced, colMap, numCols, sep, quote, comment, &nullMatcher, 0, estBytesPerRow)
			}(wi, r)
		}
	}
	if len(ranges) > 1 {
		wg.Wait()
	}

	totalRows := 0
	for _, ch := range chunks {
		if ch.err != nil {
			return nil, ch.err
		}
		totalRows += ch.nRows
	}

	// Merge typed chunks per column in parallel.
	result := make([]*series.Series, numCols)
	if numCols > 1 && totalRows >= 4096 {
		var mwg sync.WaitGroup
		for ci := 0; ci < numCols; ci++ {
			mwg.Add(1)
			go func(col int) {
				defer mwg.Done()
				result[col] = mergeColChunks(colNames[col], colTypes[col], chunks, col, totalRows)
			}(ci)
		}
		mwg.Wait()
	} else {
		for ci := 0; ci < numCols; ci++ {
			result[ci] = mergeColChunks(colNames[ci], colTypes[ci], chunks, ci, totalRows)
		}
	}

	return result, nil
}

func emptySeriesForType(name string, dt dtype.DataType) *series.Series {
	switch dt {
	case dtype.Int64:
		return series.NewInt64(name, nil)
	case dtype.Float64:
		return series.NewFloat64(name, nil)
	case dtype.Boolean:
		return series.NewBoolean(name, nil)
	default:
		return series.NewString(name, nil)
	}
}

func splitLineBytes(line []byte, sep, quote byte, dst [][]byte) [][]byte {
	start := 0
	inQ := false
	for i := 0; i < len(line); i++ {
		b := line[i]
		if inQ {
			if b == quote {
				if i+1 < len(line) && line[i+1] == quote {
					i++
				} else {
					inQ = false
				}
			}
		} else {
			if b == quote {
				inQ = true
			} else if b == sep {
				dst = append(dst, line[start:i])
				start = i + 1
			}
		}
	}
	dst = append(dst, line[start:])
	return dst
}

func unquoteBytesSample(b []byte, quote byte) []byte {
	if len(b) >= 2 && b[0] == quote && b[len(b)-1] == quote {
		return b[1 : len(b)-1]
	}
	return b
}

func parseTypedChunk(
	data []byte,
	colTypes []dtype.DataType,
	forced []bool,
	colMap []int,
	numCols int,
	sep, quote, comment byte,
	nullMatcher *fastNullMatcher,
	maxRows int,
	estBytesPerRow int,
) chunkParsed {
	estRows := len(data)/estBytesPerRow + 16
	if maxRows > 0 && estRows > maxRows {
		estRows = maxRows
	}

	cols := make([]colChunkBuf, numCols)
	for ci, dt := range colTypes {
		cols[ci].dt = dt
		switch dt {
		case dtype.Int64:
			cols[ci].int64s = make([]int64, 0, estRows)
		case dtype.Float64:
			cols[ci].float64s = make([]float64, 0, estRows)
		case dtype.Boolean:
			cols[ci].bools = make([]byte, 0, estRows)
		default:
			cols[ci].strData = make([]byte, 0, estRows*8)
			cols[ci].strOffs = make([]int32, 1, estRows+1)
			cols[ci].strOffs[0] = 0
		}
	}

	// Reusable scratch buffer for unescaping quoted fields.
	var unquoteScratch []byte

	nRows := 0
	pos := 0
	dataLen := len(data)

	for pos < dataLen {
		if maxRows > 0 && nRows >= maxRows {
			break
		}
		nlIdx := bytes.IndexByte(data[pos:], '\n')
		var line []byte
		if nlIdx < 0 {
			line = data[pos:]
			pos = dataLen
		} else {
			line = data[pos : pos+nlIdx]
			pos += nlIdx + 1
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			continue
		}
		if comment != 0 && line[0] == comment {
			continue
		}

		// Parse fields inline on this line without allocating []byte slices.
		rawCol := 0
		fStart := 0
		inQ := false
		hasQ := false
		lineLen := len(line)
		writtenCols := 0

		for i := 0; i <= lineLen; i++ {
			if i < lineLen {
				b := line[i]
				if inQ {
					if b == quote {
						if i+1 < lineLen && line[i+1] == quote {
							i++
						} else {
							inQ = false
						}
					}
					continue
				}
				if b == quote {
					inQ = true
					hasQ = true
					continue
				}
				if b != sep {
					continue
				}
			}

			// Field [fStart:i] completed.
			outCol := rawCol
			if colMap != nil {
				if rawCol < len(colMap) {
					outCol = colMap[rawCol]
				} else {
					outCol = -1
				}
			}
			if outCol >= 0 && outCol < numCols {
				field := line[fStart:i]
				if hasQ {
					field = unquoteFieldBytes(field, quote, &unquoteScratch)
				}
				if err := appendTypedField(&cols[outCol], field, nRows, nullMatcher, forced[outCol]); err != nil {
					return chunkParsed{err: err}
				}
				writtenCols++
			}

			rawCol++
			fStart = i + 1
			hasQ = false
		}

		// Pad any missing trailing columns with empty field.
		if writtenCols < numCols {
			for ci := 0; ci < numCols; ci++ {
				if colLen(&cols[ci]) <= nRows {
					if err := appendTypedField(&cols[ci], nil, nRows, nullMatcher, forced[ci]); err != nil {
						return chunkParsed{err: err}
					}
				}
			}
		}

		nRows++
	}

	return chunkParsed{cols: cols, nRows: nRows}
}

func colLen(c *colChunkBuf) int {
	switch c.dt {
	case dtype.Int64:
		return len(c.int64s)
	case dtype.Float64:
		return len(c.float64s)
	case dtype.Boolean:
		return len(c.bools)
	default:
		return len(c.strOffs) - 1
	}
}

func unquoteFieldBytes(field []byte, quote byte, scratch *[]byte) []byte {
	if len(field) >= 2 && field[0] == quote && field[len(field)-1] == quote {
		field = field[1 : len(field)-1]
	}
	if bytes.IndexByte(field, quote) < 0 {
		return field
	}
	buf := (*scratch)[:0]
	for i := 0; i < len(field); i++ {
		if field[i] == quote && i+1 < len(field) && field[i+1] == quote {
			buf = append(buf, quote)
			i++
		} else {
			buf = append(buf, field[i])
		}
	}
	*scratch = buf
	return buf
}

func appendTypedField(c *colChunkBuf, field []byte, rowIdx int, nullMatcher *fastNullMatcher, isForced bool) error {
	switch c.dt {
	case dtype.Int64:
		trimmed := trimSpaceBytesFast(field)
		if nullMatcher.isNull(trimmed) {
			c.int64s = append(c.int64s, 0)
			c.nulls = append(c.nulls, int32(rowIdx))
			return nil
		}
		v, ok := parseInt64Fast(trimmed)
		if !ok {
			if isForced {
				return fmt.Errorf("golars: csv: cannot parse %q as Int64", string(trimmed))
			}
			return errFastFallback
		}
		c.int64s = append(c.int64s, v)
		return nil

	case dtype.Float64:
		trimmed := trimSpaceBytesFast(field)
		if nullMatcher.isNull(trimmed) {
			c.float64s = append(c.float64s, 0)
			c.nulls = append(c.nulls, int32(rowIdx))
			return nil
		}
		v, ok := parseFloat64Fast(trimmed)
		if !ok {
			if isForced {
				return fmt.Errorf("golars: csv: cannot parse %q as Float64", string(trimmed))
			}
			return errFastFallback
		}
		c.float64s = append(c.float64s, v)
		return nil

	case dtype.Boolean:
		trimmed := trimSpaceBytesFast(field)
		if nullMatcher.isNull(trimmed) {
			c.bools = append(c.bools, 0)
			c.nulls = append(c.nulls, int32(rowIdx))
			return nil
		}
		v, ok := parseBoolFast(trimmed)
		if !ok {
			if isForced {
				return fmt.Errorf("golars: csv: cannot parse %q as Boolean", string(trimmed))
			}
			return errFastFallback
		}
		if v {
			c.bools = append(c.bools, 1)
		} else {
			c.bools = append(c.bools, 0)
		}
		return nil

	default: // String
		if nullMatcher.isNull(field) {
			c.strOffs = append(c.strOffs, int32(len(c.strData)))
			c.nulls = append(c.nulls, int32(rowIdx))
			return nil
		}
		c.strData = append(c.strData, field...)
		c.strOffs = append(c.strOffs, int32(len(c.strData)))
		return nil
	}
}

func mergeColChunks(name string, dt dtype.DataType, chunks []chunkParsed, colIdx, totalRows int) *series.Series {
	// Build validity bitmap only if any chunk has nulls.
	hasNulls := false
	for i := range chunks {
		if len(chunks[i].cols[colIdx].nulls) > 0 {
			hasNulls = true
			break
		}
	}
	var validity *bitmap.Bitmap
	if hasNulls {
		validity = bitmap.New(totalRows)
		rowOff := 0
		for i := range chunks {
			for _, nr := range chunks[i].cols[colIdx].nulls {
				validity.Clear(rowOff + int(nr))
			}
			rowOff += chunks[i].nRows
		}
	}

	switch dt {
	case dtype.Int64:
		if len(chunks) == 1 {
			return series.New(name, array.NewInt64Array(chunks[0].cols[colIdx].int64s, validity))
		}
		out := make([]int64, totalRows)
		off := 0
		for i := range chunks {
			src := chunks[i].cols[colIdx].int64s
			copy(out[off:], src)
			off += len(src)
		}
		return series.New(name, array.NewInt64Array(out, validity))

	case dtype.Float64:
		if len(chunks) == 1 {
			return series.New(name, array.NewFloat64Array(chunks[0].cols[colIdx].float64s, validity))
		}
		out := make([]float64, totalRows)
		off := 0
		for i := range chunks {
			src := chunks[i].cols[colIdx].float64s
			copy(out[off:], src)
			off += len(src)
		}
		return series.New(name, array.NewFloat64Array(out, validity))

	case dtype.Boolean:
		bm := bitmap.NewEmpty(totalRows)
		off := 0
		for i := range chunks {
			for _, b := range chunks[i].cols[colIdx].bools {
				if b != 0 {
					bm.Set(off)
				}
				off++
			}
		}
		return series.New(name, array.NewBooleanArrayFromBitmap(bm, validity))

	default: // String
		if len(chunks) == 1 {
			c := &chunks[0].cols[colIdx]
			return series.New(name, array.NewStringArrayFromBytes(c.strData, c.strOffs, validity))
		}
		totalBytes := 0
		for i := range chunks {
			totalBytes += len(chunks[i].cols[colIdx].strData)
		}
		data := make([]byte, totalBytes)
		offsets := make([]int32, totalRows+1)
		offsets[0] = 0
		byteOff := int32(0)
		rowOff := 0
		for i := range chunks {
			c := &chunks[i].cols[colIdx]
			copy(data[byteOff:], c.strData)
			srcOffs := c.strOffs
			for j := 1; j < len(srcOffs); j++ {
				offsets[rowOff+j] = srcOffs[j] + byteOff
			}
			byteOff += int32(len(c.strData))
			rowOff += chunks[i].nRows
		}
		return series.New(name, array.NewStringArrayFromBytes(data, offsets, validity))
	}
}
