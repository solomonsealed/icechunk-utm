package utmdb

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"

	geozarr "github.com/solomonsealed/geozarr-go"
	"github.com/solomonsealed/icechunk-utm/space"
)

// The declarations as rioxarray and GDAL write them, with the colon in the
// name. Upstream's v0.1 says proj and spatial, which is what geozarr-go's
// InsertAttrs writes, but rioxarray matches by name: with those, rio.crs is
// None and rio.transform() the identity, with no error. GDAL matches by UUID,
// and geozarr-go reads both.
var (
	projDeclaration = map[string]any{
		"schema_url":  "https://raw.githubusercontent.com/zarr-conventions/geo-proj/refs/tags/v1/schema.json",
		"spec_url":    "https://github.com/zarr-conventions/geo-proj/blob/v1/README.md",
		"uuid":        "f17cb550-5864-4468-aeb7-f3180cfb622f",
		"name":        "proj:",
		"description": "Coordinate reference system information for geospatial data",
	}
	spatialDeclaration = map[string]any{
		"schema_url":  "https://raw.githubusercontent.com/zarr-conventions/spatial/refs/tags/v1/schema.json",
		"spec_url":    "https://github.com/zarr-conventions/spatial/blob/v1/README.md",
		"uuid":        "689b58e2-cf7b-45e0-9fff-9cfc0883d6b4",
		"name":        "spatial:",
		"description": "Spatial coordinate information",
	}
)

func zoneAttrs(z space.Zone) map[string]any {
	return map[string]any{
		"zarr_conventions": []any{projDeclaration},
		"proj:code":        fmt.Sprintf("EPSG:%d", z.EPSG()),
	}
}

func transformAttr(l space.Layout) []any {
	t := l.Transform()
	return []any{t[0], t[1], t[2], t[3], t[4], t[5]}
}

func bboxAttr(z space.Zone) []any {
	x0, y0, x1, y1 := z.Extent()
	return []any{float64(x0), float64(y0), float64(x1), float64(y1)}
}

// levelAttrs are the convention attributes of a level's arrays.
func levelAttrs(l space.Layout) map[string]any {
	rows, cols := l.Shape()
	return map[string]any{
		"zarr_conventions":       []any{projDeclaration, spatialDeclaration},
		"proj:code":              fmt.Sprintf("EPSG:%d", l.Zone.EPSG()),
		"spatial:dimensions":     []any{"y", "x"},
		"spatial:transform_type": "affine",
		"spatial:transform":      transformAttr(l),
		"spatial:shape":          []any{int64(rows), int64(cols)},
		"spatial:bbox":           bboxAttr(l.Zone),
		"spatial:registration":   "pixel",
	}
}

// pyramidAttrs are the attributes of a layer's group in a zone: its pyramid,
// and the georeferencing its levels share. The pyramid has no resampling_method
// if method is "".
func pyramidAttrs(z space.Zone, levels []space.Level, method string) (map[string]any, error) {
	layout := make([]any, len(levels))
	for i, lv := range levels {
		l := space.Layout{Zone: z, Level: lv}
		rows, cols := l.Shape()
		e := geozarr.NewAttrs("asset", lv.String())
		if i > 0 {
			f := lv.Cell() / levels[i-1].Cell()
			e.Set("derived_from", levels[i-1].String())
			// Each level's spatial:transform places it. The translation is 0, as
			// geozarr-go writes it: GDAL ignores any other value, with a warning.
			e.Set("transform", geozarr.NewAttrs("scale", []any{f, f}, "translation", []any{0.0, 0.0}))
		}
		e.Set("spatial:transform", transformAttr(l))
		e.Set("spatial:shape", []any{int64(rows), int64(cols)})
		layout[i] = e
	}
	ms := geozarr.NewAttrs("layout", layout)
	if method != "" {
		ms.Set("resampling_method", method)
	}
	attrs, err := geozarr.MultiscalesConvention.InsertAttrs(nil, geozarr.NewAttrs("multiscales", ms), "", false)
	if err != nil {
		return nil, err
	}
	attrs.Set("spatial:dimensions", []any{"y", "x"})
	attrs.Set("spatial:bbox", bboxAttr(z))
	attrs.Set("spatial:registration", "pixel")
	attrs.Set("proj:code", fmt.Sprintf("EPSG:%d", z.EPSG()))
	decls, _ := attrs.Get("zarr_conventions")
	attrs.Set("zarr_conventions", append(decls.([]any), spatialDeclaration, projDeclaration))
	return attrs.Map(), nil
}

// fillAttr returns the _FillValue attribute of a fill value as xarray reads it
// from Zarr v3: integers as themselves, and floats base64-encoded, little-endian,
// as float64. NaN needs none, since float cells read as NaN anyway.
func fillAttr(fill any) (any, bool) {
	switch v := fill.(type) {
	case int8, int16, int32, int64, int, uint8, uint16, uint32, uint64, uint:
		return v, true
	case float32:
		return fillAttr(float64(v))
	case float64:
		if math.IsNaN(v) {
			return nil, false
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], math.Float64bits(v))
		return base64.StdEncoding.EncodeToString(b[:]), true
	}
	return nil, false
}

// toFloat converts a decoded JSON number.
func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}
