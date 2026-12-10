package parquet

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"

	"github.com/msjurset/golars/internal/array"
	"github.com/msjurset/golars/internal/dataframe"
	"github.com/msjurset/golars/internal/dtype"
	"github.com/msjurset/golars/internal/series"
)

// WriteOption is a functional option for Parquet writing.
type WriteOption func(*writeOptions)

type writeOptions struct {
	codec Codec
}

func defaultWriteOptions() writeOptions {
	return writeOptions{
		codec: &uncompressedCodec{},
	}
}

// WithCompression sets the compression codec for Parquet writing.
// Supported values: "none" (or "uncompressed"), "snappy".
func WithCompression(codec string) WriteOption {
	return func(o *writeOptions) {
		switch strings.ToLower(codec) {
		case "snappy":
			o.codec = &snappyCodec{}
		default:
			o.codec = &uncompressedCodec{}
		}
	}
}

// WriteFile writes a DataFrame to a Parquet file at the given path.
func WriteFile(path string, df *dataframe.DataFrame, opts ...WriteOption) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("golars: parquet: creating file: %w", err)
	}
	defer f.Close()

	if err := Write(f, df, opts...); err != nil {
		return err
	}
	return f.Close()
}

// Write writes a DataFrame as Parquet to an io.Writer.
func Write(w io.Writer, df *dataframe.DataFrame, opts ...WriteOption) error {
	options := defaultWriteOptions()
	for _, o := range opts {
		o(&options)
	}

	// Write magic.
	if _, err := w.Write(magic[:]); err != nil {
		return fmt.Errorf("golars: parquet: writing magic: %w", err)
	}

	columns := df.Columns()
	numRows := int64(df.Height())
	numCols := len(columns)

	// Encode each column's data page and track offsets.
	type colPage struct {
		headerBytes    []byte
		dataBytes      []byte
		offset         int64
		uncompressedSz int32
	}

	// Encode each column's data page in parallel.
	pages := make([]colPage, numCols)
	errs := make([]error, numCols)

	if numCols > 1 && numRows >= 1024 {
		var wg sync.WaitGroup
		for i, col := range columns {
			wg.Add(1)
			go func(idx int, c *series.Series) {
				defer wg.Done()
				pageData, err := encodeColumnData(c)
				if err != nil {
					errs[idx] = err
					return
				}
				uncompressedSize := int32(len(pageData))
				compressed := options.codec.Compress(pageData)
				compressedSize := int32(len(compressed))
				ph := &pageHeader{
					Type:              PageDataPage,
					UncompressedSize:  uncompressedSize,
					CompressedSize:    compressedSize,
					HasDataPageHeader: true,
					DataPageNumValues: int32(c.Len()),
					DataPageEncoding:  EncodingPlain,
					DataPageDefEnc:    EncodingPlain,
					DataPageRepEnc:    EncodingPlain,
				}
				pages[idx] = colPage{
					headerBytes:    encodePageHeader(ph),
					dataBytes:      compressed,
					uncompressedSz: uncompressedSize,
				}
			}(i, col)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
	} else {
		for i, col := range columns {
			pageData, err := encodeColumnData(col)
			if err != nil {
				return err
			}
			uncompressedSize := int32(len(pageData))
			compressed := options.codec.Compress(pageData)
			compressedSize := int32(len(compressed))
			ph := &pageHeader{
				Type:              PageDataPage,
				UncompressedSize:  uncompressedSize,
				CompressedSize:    compressedSize,
				HasDataPageHeader: true,
				DataPageNumValues: int32(col.Len()),
				DataPageEncoding:  EncodingPlain,
				DataPageDefEnc:    EncodingPlain,
				DataPageRepEnc:    EncodingPlain,
			}
			pages[i] = colPage{
				headerBytes:    encodePageHeader(ph),
				dataBytes:      compressed,
				uncompressedSz: uncompressedSize,
			}
		}
	}

	offset := int64(4) // after the initial magic
	for i := range pages {
		pages[i].offset = offset
		offset += int64(len(pages[i].headerBytes)) + int64(len(pages[i].dataBytes))
	}

	// Write all column data pages.
	for _, p := range pages {
		if _, err := w.Write(p.headerBytes); err != nil {
			return fmt.Errorf("golars: parquet: writing page header: %w", err)
		}
		if _, err := w.Write(p.dataBytes); err != nil {
			return fmt.Errorf("golars: parquet: writing page data: %w", err)
		}
	}

	// Build file metadata.
	schema := buildSchema(columns)
	chunks := make([]columnChunk, numCols)
	var totalByteSize int64

	codecID := options.codec.CodecID()

	for i, p := range pages {
		totalCompressed := int64(len(p.headerBytes)) + int64(len(p.dataBytes))
		totalUncompressed := int64(len(p.headerBytes)) + int64(p.uncompressedSz)
		totalByteSize += totalCompressed
		chunks[i] = columnChunk{
			FileOffset: p.offset,
			MetaData: columnMetaData{
				Type:                  golarsTypeToParquet(columns[i].DataType()),
				PathInSchema:          []string{columns[i].Name()},
				Codec:                 codecID,
				NumValues:             int64(columns[i].Len()),
				TotalUncompressedSize: totalUncompressed,
				TotalCompressedSize:   totalCompressed,
				DataPageOffset:        p.offset,
			},
		}
	}

	md := &fileMetaData{
		Version: 1,
		Schema:  schema,
		NumRows: numRows,
		RowGroups: []rowGroup{
			{
				Columns:       chunks,
				TotalByteSize: totalByteSize,
				NumRows:       numRows,
			},
		},
	}

	metaBytes := encodeFileMetaData(md)

	// Write file metadata.
	if _, err := w.Write(metaBytes); err != nil {
		return fmt.Errorf("golars: parquet: writing metadata: %w", err)
	}

	// Write metadata length as 4-byte LE int32.
	if err := writeLE32(w, int32(len(metaBytes))); err != nil {
		return fmt.Errorf("golars: parquet: writing metadata length: %w", err)
	}

	// Write trailing magic.
	if _, err := w.Write(magic[:]); err != nil {
		return fmt.Errorf("golars: parquet: writing trailing magic: %w", err)
	}

	return nil
}

// buildSchema creates the schema elements for the file metadata.
// The first element is the root with num_children equal to the column count.
func buildSchema(columns []*series.Series) []schemaElement {
	elements := make([]schemaElement, 0, len(columns)+1)

	// Root schema element.
	elements = append(elements, schemaElement{
		Name:           "schema",
		NumChildren:    int32(len(columns)),
		HasNumChildren: true,
	})

	for _, col := range columns {
		ptype := golarsTypeToParquet(col.DataType())
		rep := int32(RepOptional) // all columns are optional to support nulls
		elements = append(elements, schemaElement{
			Name:           col.Name(),
			Type:           ptype,
			HasType:        true,
			RepetitionType: rep,
			HasRepetition:  true,
		})
	}

	return elements
}

// golarsTypeToParquet maps golars data types to Parquet physical types.
func golarsTypeToParquet(dt dtype.DataType) int32 {
	switch dt {
	case dtype.Boolean:
		return TypeBoolean
	case dtype.Int8, dtype.Int16, dtype.Int32, dtype.UInt8, dtype.UInt16:
		return TypeInt32
	case dtype.Int64, dtype.UInt32, dtype.UInt64:
		return TypeInt64
	case dtype.Float32:
		return TypeFloat
	case dtype.Float64:
		return TypeDouble
	case dtype.String:
		return TypeByteArray
	default:
		return TypeByteArray
	}
}

// encodeColumnData encodes a column's data page payload (definition levels + values).
func encodeColumnData(col *series.Series) ([]byte, error) {
	n := col.Len()
	validity := col.Validity()
	hasNulls := validity != nil
	validCount := n
	if hasNulls {
		validCount = validity.PopCount()
	}

	// Determine exact output buffer size for single-allocation encoding.
	var payloadSize int
	switch col.DataType() {
	case dtype.Boolean:
		payloadSize = validCount
	case dtype.Int8, dtype.Int16, dtype.Int32, dtype.UInt8, dtype.UInt16, dtype.Float32:
		payloadSize = validCount * 4
	case dtype.Int64, dtype.UInt32, dtype.UInt64, dtype.Float64:
		payloadSize = validCount * 8
	case dtype.String:
		if sa, ok := col.Array().(*array.StringArray); ok {
			payloadSize = validCount*4 + len(sa.Data())
		}
	default:
		return nil, fmt.Errorf("golars: parquet: unsupported data type %v for column %q", col.DataType(), col.Name())
	}

	buf := make([]byte, n+payloadSize)

	// Write definition levels: 1 byte per value (0=null, 1=present).
	if !hasNulls {
		for i := 0; i < n; i++ {
			buf[i] = 1
		}
	} else {
		for i := 0; i < n; i++ {
			if validity.IsSet(i) {
				buf[i] = 1
			}
		}
	}

	pos := n

	// Write data values in PLAIN encoding.
	switch col.DataType() {
	case dtype.Boolean:
		ba := col.BooleanArray()
		if ba == nil {
			return nil, fmt.Errorf("golars: parquet: expected boolean array for column %q", col.Name())
		}
		bm := ba.DataBitmap()
		for i := 0; i < n; i++ {
			if !hasNulls || validity.IsSet(i) {
				if bm.IsSet(i) {
					buf[pos] = 1
				}
				pos++
			}
		}

	case dtype.Int32:
		if ta, ok := col.Array().(*array.TypedArray[int32]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(v))
					pos += 4
				}
			}
		}

	case dtype.Int8:
		if ta, ok := col.Array().(*array.TypedArray[int8]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(v)))
					pos += 4
				}
			}
		}

	case dtype.Int16:
		if ta, ok := col.Array().(*array.TypedArray[int16]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(v)))
					pos += 4
				}
			}
		}

	case dtype.UInt8:
		if ta, ok := col.Array().(*array.TypedArray[uint8]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(v)))
					pos += 4
				}
			}
		}

	case dtype.UInt16:
		if ta, ok := col.Array().(*array.TypedArray[uint16]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(int32(v)))
					pos += 4
				}
			}
		}

	case dtype.Int64:
		if ta, ok := col.Array().(*array.TypedArray[int64]); ok {
			vals := ta.Values()
			if !hasNulls {
				for _, v := range vals {
					binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(v))
					pos += 8
				}
			} else {
				for i, v := range vals {
					if validity.IsSet(i) {
						binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(v))
						pos += 8
					}
				}
			}
		}

	case dtype.UInt32:
		if ta, ok := col.Array().(*array.TypedArray[uint32]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(v))
					pos += 8
				}
			}
		}

	case dtype.UInt64:
		if ta, ok := col.Array().(*array.TypedArray[uint64]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint64(buf[pos:pos+8], v)
					pos += 8
				}
			}
		}

	case dtype.Float32:
		if ta, ok := col.Array().(*array.TypedArray[float32]); ok {
			vals := ta.Values()
			for i, v := range vals {
				if !hasNulls || validity.IsSet(i) {
					binary.LittleEndian.PutUint32(buf[pos:pos+4], math.Float32bits(v))
					pos += 4
				}
			}
		}

	case dtype.Float64:
		if ta, ok := col.Array().(*array.TypedArray[float64]); ok {
			vals := ta.Values()
			if !hasNulls {
				for _, v := range vals {
					binary.LittleEndian.PutUint64(buf[pos:pos+8], math.Float64bits(v))
					pos += 8
				}
			} else {
				for i, v := range vals {
					if validity.IsSet(i) {
						binary.LittleEndian.PutUint64(buf[pos:pos+8], math.Float64bits(v))
						pos += 8
					}
				}
			}
		}

	case dtype.String:
		if sa, ok := col.Array().(*array.StringArray); ok {
			sData := sa.Data()
			sOffs := sa.Offsets()
			if !hasNulls {
				for i := 0; i < n; i++ {
					s, e := sOffs[i], sOffs[i+1]
					ln := int(e - s)
					binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(ln))
					pos += 4
					copy(buf[pos:pos+ln], sData[s:e])
					pos += ln
				}
			} else {
				for i := 0; i < n; i++ {
					if validity.IsSet(i) {
						s, e := sOffs[i], sOffs[i+1]
						ln := int(e - s)
						binary.LittleEndian.PutUint32(buf[pos:pos+4], uint32(ln))
						pos += 4
						copy(buf[pos:pos+ln], sData[s:e])
						pos += ln
					}
				}
			}
		}
	}

	return buf[:pos], nil
}
