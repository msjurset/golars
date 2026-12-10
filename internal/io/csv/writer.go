package csv

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/msjurset/golars/internal/array"
	"github.com/msjurset/golars/internal/bitmap"
	"github.com/msjurset/golars/internal/dtype"
	"github.com/msjurset/golars/internal/series"
)

// WriteOptions configures CSV writing behavior.
type WriteOptions struct {
	Separator rune
	Quote     rune
	NullValue string
	HasHeader bool
	QuoteAll  bool // quote all fields, not just those needing it
}

// DefaultWriteOptions returns sensible defaults for CSV writing.
func DefaultWriteOptions() WriteOptions {
	return WriteOptions{
		Separator: ',',
		Quote:     '"',
		NullValue: "",
		HasHeader: true,
	}
}

// WriteOption is a functional option for CSV writing.
type WriteOption func(*WriteOptions)

// WriteSeparator sets the field separator for writing.
func WriteSeparator(sep rune) WriteOption {
	return func(o *WriteOptions) { o.Separator = sep }
}

// WriteNullValue sets the string representation of null values.
func WriteNullValue(v string) WriteOption {
	return func(o *WriteOptions) { o.NullValue = v }
}

// WriteHasHeader controls whether the header row is written.
func WriteHasHeader(has bool) WriteOption {
	return func(o *WriteOptions) { o.HasHeader = has }
}

// WriteFile writes Series columns to a CSV file.
func WriteFile(path string, columns []*series.Series, opts ...WriteOption) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("golars: csv: %w", err)
	}
	defer f.Close()
	return Write(f, columns, opts...)
}

// colWriter caches typed slice references for fast zero-allocation formatting.
type colWriter struct {
	dt       dtype.DataType
	validity *bitmap.Bitmap
	int64s   []int64
	int32s   []int32
	int16s   []int16
	int8s    []int8
	uint64s  []uint64
	uint32s  []uint32
	uint16s  []uint16
	uint8s   []uint8
	float64s []float64
	float32s []float32
	strArr   *array.StringArray
	strData  []byte
	strOffs  []int32
	boolArr  *array.BooleanArray
	boolBm   *bitmap.Bitmap
}

func newColWriter(s *series.Series) colWriter {
	cw := colWriter{
		dt:       s.DataType(),
		validity: s.Validity(),
	}
	arr := s.Array()
	switch cw.dt {
	case dtype.Int64, dtype.DateTime, dtype.Time, dtype.Duration:
		if ta, ok := arr.(*array.TypedArray[int64]); ok {
			cw.int64s = ta.Values()
		}
	case dtype.Int32, dtype.Date:
		if ta, ok := arr.(*array.TypedArray[int32]); ok {
			cw.int32s = ta.Values()
		}
	case dtype.Int16:
		if ta, ok := arr.(*array.TypedArray[int16]); ok {
			cw.int16s = ta.Values()
		}
	case dtype.Int8:
		if ta, ok := arr.(*array.TypedArray[int8]); ok {
			cw.int8s = ta.Values()
		}
	case dtype.UInt64:
		if ta, ok := arr.(*array.TypedArray[uint64]); ok {
			cw.uint64s = ta.Values()
		}
	case dtype.UInt32:
		if ta, ok := arr.(*array.TypedArray[uint32]); ok {
			cw.uint32s = ta.Values()
		}
	case dtype.UInt16:
		if ta, ok := arr.(*array.TypedArray[uint16]); ok {
			cw.uint16s = ta.Values()
		}
	case dtype.UInt8:
		if ta, ok := arr.(*array.TypedArray[uint8]); ok {
			cw.uint8s = ta.Values()
		}
	case dtype.Float64:
		if ta, ok := arr.(*array.TypedArray[float64]); ok {
			cw.float64s = ta.Values()
		}
	case dtype.Float32:
		if ta, ok := arr.(*array.TypedArray[float32]); ok {
			cw.float32s = ta.Values()
		}
	case dtype.String:
		if sa, ok := arr.(*array.StringArray); ok {
			cw.strArr = sa
			cw.strData = sa.Data()
			cw.strOffs = sa.Offsets()
		}
	case dtype.Boolean:
		if ba, ok := arr.(*array.BooleanArray); ok {
			cw.boolArr = ba
			cw.boolBm = ba.DataBitmap()
		}
	}
	return cw
}

// appendRowRange formats rows [start, end) into dst and returns the extended slice.
func appendRowRange(
	dst []byte,
	cols []colWriter,
	start, end int,
	sepBytes []byte,
	sepByte, quoteByte byte,
	isASCII bool,
	sepRune, quoteRune rune,
	quoteAll bool,
	nullVal []byte,
) []byte {
	nCols := len(cols)
	for row := start; row < end; row++ {
		for ci := 0; ci < nCols; ci++ {
			if ci > 0 {
				if isASCII {
					dst = append(dst, sepByte)
				} else {
					dst = append(dst, sepBytes...)
				}
			}
			cw := &cols[ci]
			if cw.validity != nil && !cw.validity.IsSet(row) {
				dst = append(dst, nullVal...)
				continue
			}
			switch cw.dt {
			case dtype.Int64, dtype.DateTime, dtype.Time, dtype.Duration:
				if quoteAll {
					dst = append(dst, quoteByte)
					dst = strconv.AppendInt(dst, cw.int64s[row], 10)
					dst = append(dst, quoteByte)
				} else {
					dst = strconv.AppendInt(dst, cw.int64s[row], 10)
				}
			case dtype.Float64:
				if quoteAll {
					dst = append(dst, quoteByte)
					dst = strconv.AppendFloat(dst, cw.float64s[row], 'g', -1, 64)
					dst = append(dst, quoteByte)
				} else {
					dst = strconv.AppendFloat(dst, cw.float64s[row], 'g', -1, 64)
				}
			case dtype.String:
				sBytes := cw.strData[cw.strOffs[row]:cw.strOffs[row+1]]
				if isASCII {
					dst = appendQuotedBytesASCII(dst, sBytes, sepByte, quoteByte, quoteAll)
				} else {
					dst = append(dst, quoteField(string(sBytes), sepRune, quoteRune, quoteAll)...)
				}
			case dtype.Boolean:
				if quoteAll {
					dst = append(dst, quoteByte)
				}
				if cw.boolBm.IsSet(row) {
					dst = append(dst, "true"...)
				} else {
					dst = append(dst, "false"...)
				}
				if quoteAll {
					dst = append(dst, quoteByte)
				}
			case dtype.Int32, dtype.Date:
				if quoteAll {
					dst = append(dst, quoteByte)
					dst = strconv.AppendInt(dst, int64(cw.int32s[row]), 10)
					dst = append(dst, quoteByte)
				} else {
					dst = strconv.AppendInt(dst, int64(cw.int32s[row]), 10)
				}
			case dtype.Int16:
				dst = strconv.AppendInt(dst, int64(cw.int16s[row]), 10)
			case dtype.Int8:
				dst = strconv.AppendInt(dst, int64(cw.int8s[row]), 10)
			case dtype.UInt64:
				dst = strconv.AppendUint(dst, cw.uint64s[row], 10)
			case dtype.UInt32:
				dst = strconv.AppendUint(dst, uint64(cw.uint32s[row]), 10)
			case dtype.UInt16:
				dst = strconv.AppendUint(dst, uint64(cw.uint16s[row]), 10)
			case dtype.UInt8:
				dst = strconv.AppendUint(dst, uint64(cw.uint8s[row]), 10)
			case dtype.Float32:
				dst = strconv.AppendFloat(dst, float64(cw.float32s[row]), 'g', -1, 32)
			}
		}
		dst = append(dst, '\n')
	}
	return dst
}

func appendQuotedBytesASCII(dst, s []byte, sep, quote byte, quoteAll bool) []byte {
	needsQuote := quoteAll
	if !needsQuote {
		for _, b := range s {
			if b == sep || b == quote || b == '\n' || b == '\r' {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return append(dst, s...)
	}
	dst = append(dst, quote)
	for _, b := range s {
		if b == quote {
			dst = append(dst, quote, quote)
		} else {
			dst = append(dst, b)
		}
	}
	return append(dst, quote)
}

// Write writes Series columns as CSV to an io.Writer.
func Write(w io.Writer, columns []*series.Series, opts ...WriteOption) error {
	options := DefaultWriteOptions()
	for _, o := range opts {
		o(&options)
	}

	if len(columns) == 0 {
		return nil
	}

	height := columns[0].Len()
	sepStr := string(options.Separator)
	sepBytes := []byte(sepStr)
	isASCII := options.Separator < utf8.RuneSelf && options.Quote < utf8.RuneSelf
	sepByte := byte(options.Separator)
	quoteByte := byte(options.Quote)
	nullBytes := []byte(options.NullValue)

	bw := bufio.NewWriterSize(w, 64*1024)

	// Write header
	if options.HasHeader {
		names := make([]string, len(columns))
		for i, c := range columns {
			names[i] = quoteField(c.Name(), options.Separator, options.Quote, options.QuoteAll)
		}
		if _, err := bw.WriteString(strings.Join(names, sepStr) + "\n"); err != nil {
			return fmt.Errorf("golars: csv: write header: %w", err)
		}
	}

	if height == 0 {
		return bw.Flush()
	}

	cols := make([]colWriter, len(columns))
	for i, c := range columns {
		cols[i] = newColWriter(c)
	}

	// Parallel formatting for large DataFrames.
	nWorkers := runtime.GOMAXPROCS(0)
	if height >= 4096 && nWorkers > 1 {
		if nWorkers > height/1024 {
			nWorkers = height / 1024
		}
		chunkSize := (height + nWorkers - 1) / nWorkers
		chunks := make([][]byte, nWorkers)
		estRowBytes := len(cols) * 12

		var wg sync.WaitGroup
		for wi := 0; wi < nWorkers; wi++ {
			start := wi * chunkSize
			end := start + chunkSize
			if end > height {
				end = height
			}
			if start >= end {
				break
			}
			wg.Add(1)
			go func(idx, s, e int) {
				defer wg.Done()
				buf := make([]byte, 0, (e-s)*estRowBytes)
				chunks[idx] = appendRowRange(buf, cols, s, e, sepBytes, sepByte, quoteByte, isASCII, options.Separator, options.Quote, options.QuoteAll, nullBytes)
			}(wi, start, end)
		}
		wg.Wait()

		for _, chunk := range chunks {
			if len(chunk) > 0 {
				if _, err := bw.Write(chunk); err != nil {
					return fmt.Errorf("golars: csv: write: %w", err)
				}
			}
		}
		return bw.Flush()
	}

	// Sequential path with chunked buffer to keep memory small.
	const batchRows = 2048
	buf := make([]byte, 0, batchRows*len(cols)*12)
	for start := 0; start < height; start += batchRows {
		end := start + batchRows
		if end > height {
			end = height
		}
		buf = appendRowRange(buf[:0], cols, start, end, sepBytes, sepByte, quoteByte, isASCII, options.Separator, options.Quote, options.QuoteAll, nullBytes)
		if _, err := bw.Write(buf); err != nil {
			return fmt.Errorf("golars: csv: write: %w", err)
		}
	}

	return bw.Flush()
}

// quoteField quotes a field if it contains the separator, quote character,
// or newline.
func quoteField(s string, sep, quote rune, quoteAll bool) string {
	needsQuote := quoteAll
	if !needsQuote {
		for _, r := range s {
			if r == sep || r == quote || r == '\n' || r == '\r' {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return s
	}
	q := string(quote)
	escaped := strings.ReplaceAll(s, q, q+q)
	return q + escaped + q
}
