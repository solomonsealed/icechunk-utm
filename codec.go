package utmdb

import (
	"encoding/binary"
	"fmt"
	"math"

	zarr "github.com/solomonsealed/zarr-go"
)

// codec converts between a variable's stored bytes and physical values, as CF
// says: value = stored × scale_factor + add_offset. NaN stands for no data.
type codec struct {
	kind          zarr.Kind
	size          int
	scale, offset float64
	fill          []byte
	// lo ≤ s < hi is the stored range of an integer type. Both are powers of
	// two, which a float64 holds exactly: the greatest int64, 2^63 - 1, isn't.
	lo, hi float64
}

func newCodec(a *zarr.Array) (*codec, error) {
	dt := a.DataType()
	c := &codec{kind: dt.Kind, size: dt.Size, scale: 1}
	if err := checkDataType(dt); err != nil {
		return nil, err
	}
	if fv := a.FillValue(); fv != nil {
		c.fill = fv.Data
	}
	if len(c.fill) != c.size {
		c.fill = make([]byte, c.size)
	}
	attrs := a.Attributes()
	if v, ok := toFloat(attrs["scale_factor"]); ok && v != 0 {
		c.scale = v
	}
	if v, ok := toFloat(attrs["add_offset"]); ok {
		c.offset = v
	}
	bits := float64(8 * c.size)
	switch c.kind {
	case zarr.KindInt:
		c.lo, c.hi = -math.Pow(2, bits-1), math.Pow(2, bits-1)
	case zarr.KindUint:
		c.lo, c.hi = 0, math.Pow(2, bits)
	}
	return c, nil
}

func checkDataType(dt zarr.DataType) error {
	switch dt.Kind {
	case zarr.KindInt, zarr.KindUint:
		if dt.Size == 1 || dt.Size == 2 || dt.Size == 4 || dt.Size == 8 {
			if dt.Bits == 0 {
				return nil
			}
		}
	case zarr.KindFloat:
		if dt.Name == "float32" || dt.Name == "float64" {
			return nil
		}
	}
	return fmt.Errorf("%w: data type %s", ErrInvalidLayer, dt.Name)
}

// decode sets dst to the first len(dst) elements of b, NaN for those that are
// the fill value.
func (c *codec) decode(dst []float64, b []byte) {
	le, kind, nan := binary.LittleEndian, c.kind, math.NaN()
	b = b[:len(dst)*c.size]
	switch c.size {
	case 1:
		fill := c.fill[0]
		for i := range dst {
			switch v := b[i]; {
			case v == fill:
				dst[i] = nan
			case kind == zarr.KindInt:
				dst[i] = float64(int8(v))
			default:
				dst[i] = float64(v)
			}
		}
	case 2:
		fill := le.Uint16(c.fill)
		for i := range dst {
			switch v := le.Uint16(b[2*i:]); {
			case v == fill:
				dst[i] = nan
			case kind == zarr.KindInt:
				dst[i] = float64(int16(v))
			default:
				dst[i] = float64(v)
			}
		}
	case 4:
		fill := le.Uint32(c.fill)
		for i := range dst {
			switch v := le.Uint32(b[4*i:]); {
			case v == fill:
				dst[i] = nan
			case kind == zarr.KindFloat:
				dst[i] = float64(math.Float32frombits(v))
			case kind == zarr.KindInt:
				dst[i] = float64(int32(v))
			default:
				dst[i] = float64(v)
			}
		}
	default:
		fill := le.Uint64(c.fill)
		for i := range dst {
			switch v := le.Uint64(b[8*i:]); {
			case v == fill:
				dst[i] = nan
			case kind == zarr.KindFloat:
				dst[i] = math.Float64frombits(v)
			case kind == zarr.KindInt:
				dst[i] = float64(int64(v))
			default:
				dst[i] = float64(v)
			}
		}
	}
	if c.scale != 1 || c.offset != 0 {
		for i, v := range dst {
			dst[i] = v*c.scale + c.offset
		}
	}
}

// encode stores v as element i of b. NaN stores the fill value.
func (c *codec) encode(b []byte, i int, v float64) error {
	e := b[i*c.size : i*c.size+c.size]
	if math.IsNaN(v) {
		copy(e, c.fill)
		return nil
	}
	s := v
	if c.scale != 1 || c.offset != 0 {
		s = (v - c.offset) / c.scale
	}
	if c.kind == zarr.KindFloat {
		if c.size == 4 {
			f := float32(s)
			if math.IsInf(float64(f), 0) && !math.IsInf(s, 0) {
				return fmt.Errorf("%w: %g in float32", ErrRange, v)
			}
			binary.LittleEndian.PutUint32(e, math.Float32bits(f))
		} else {
			binary.LittleEndian.PutUint64(e, math.Float64bits(s))
		}
		return nil
	}
	s = math.Round(s)
	// Converting a float64 outside the type gives what the platform gives.
	if !(s >= c.lo && s < c.hi) {
		return fmt.Errorf("%w: %g stores as %g, outside [%g, %g)", ErrRange, v, s, c.lo, c.hi)
	}
	switch c.kind {
	case zarr.KindInt:
		switch c.size {
		case 1:
			e[0] = byte(int8(s))
		case 2:
			binary.LittleEndian.PutUint16(e, uint16(int16(s)))
		case 4:
			binary.LittleEndian.PutUint32(e, uint32(int32(s)))
		default:
			binary.LittleEndian.PutUint64(e, uint64(int64(s)))
		}
	default:
		switch c.size {
		case 1:
			e[0] = byte(s)
		case 2:
			binary.LittleEndian.PutUint16(e, uint16(s))
		case 4:
			binary.LittleEndian.PutUint32(e, uint32(s))
		default:
			binary.LittleEndian.PutUint64(e, uint64(s))
		}
	}
	return nil
}
