package usm

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

const (
	utfI8     byte = 0x10
	utfU8     byte = 0x11
	utfI16    byte = 0x12
	utfU16    byte = 0x13
	utfI32    byte = 0x14
	utfU32    byte = 0x15
	utfI64    byte = 0x16
	utfU64    byte = 0x17
	utfF32    byte = 0x18
	utfString byte = 0x1A
	utfBytes  byte = 0x1B
)

type utfValue struct {
	typ byte
	i64 int64
	s   string
	b   []byte
}

type utfField struct {
	name  string
	value utfValue
}

type utfPage struct {
	name   string
	fields []utfField
}

func page(name string, fields ...utfField) utfPage {
	return utfPage{name: name, fields: fields}
}

func i8(name string, value int8) utfField {
	return utfField{name: name, value: utfValue{typ: utfI8, i64: int64(value)}}
}

func u8(name string, value uint8) utfField {
	return utfField{name: name, value: utfValue{typ: utfU8, i64: int64(value)}}
}

func i16(name string, value int16) utfField {
	return utfField{name: name, value: utfValue{typ: utfI16, i64: int64(value)}}
}

func u16(name string, value uint16) utfField {
	return utfField{name: name, value: utfValue{typ: utfU16, i64: int64(value)}}
}

func i32(name string, value int32) utfField {
	return utfField{name: name, value: utfValue{typ: utfI32, i64: int64(value)}}
}

func u32(name string, value uint32) utfField {
	return utfField{name: name, value: utfValue{typ: utfU32, i64: int64(value)}}
}

func i64(name string, value int64) utfField {
	return utfField{name: name, value: utfValue{typ: utfI64, i64: value}}
}

func str(name, value string) utfField {
	return utfField{name: name, value: utfValue{typ: utfString, s: value}}
}

func bytesField(name string, value []byte) utfField {
	return utfField{name: name, value: utfValue{typ: utfBytes, b: append([]byte(nil), value...)}}
}

func valuesEqual(a, b utfValue) bool {
	if a.typ != b.typ || a.i64 != b.i64 || a.s != b.s {
		return false
	}
	return bytes.Equal(a.b, b.b)
}

// packUTF writes CRI's @UTF table format. This follows the page-array layout
// used by WannaCRI: one descriptor array, recurring values, per-page values,
// strings, then optional binary data.
func packUTF(pages []utfPage) ([]byte, error) {
	if len(pages) == 0 {
		return nil, fmt.Errorf("cannot pack an empty @UTF page list")
	}
	pageName := pages[0].name
	fields := pages[0].fields
	if len(fields) == 0 {
		return nil, fmt.Errorf("@UTF page %q has no fields", pageName)
	}
	for pi, p := range pages {
		if p.name != pageName {
			return nil, fmt.Errorf("@UTF pages have different names: %q and %q", pageName, p.name)
		}
		if len(p.fields) != len(fields) {
			return nil, fmt.Errorf("@UTF page %d has a different field count", pi)
		}
		for fi := range fields {
			if p.fields[fi].name != fields[fi].name || p.fields[fi].value.typ != fields[fi].value.typ {
				return nil, fmt.Errorf("@UTF page %d schema mismatch at field %d", pi, fi)
			}
		}
	}

	stringsData := []byte("<NULL>\x00")
	pageNameOffset := len(stringsData)
	stringsData = append(stringsData, []byte(pageName)...)
	stringsData = append(stringsData, 0)

	nameOffsets := make([]uint32, len(fields))
	for i, f := range fields {
		nameOffsets[i] = uint32(len(stringsData))
		stringsData = append(stringsData, []byte(f.name)...)
		stringsData = append(stringsData, 0)
	}

	var shared, unique, byteArray []byte
	common := make([]bool, len(fields))
	if len(pages) > 1 {
		for fi := range fields {
			common[fi] = true
			for pi := 1; pi < len(pages); pi++ {
				if !valuesEqual(pages[0].fields[fi].value, pages[pi].fields[fi].value) {
					common[fi] = false
					break
				}
			}
		}
	}

	// The descriptor records are 5 bytes: occurrence/type + string-name offset.
	// First: generate column descriptors and shared values.
	for fi, f := range fields {
		if common[fi] {
			shared = append(shared, f.value.typ|(1<<5))
			shared = binary.BigEndian.AppendUint32(
				shared, nameOffsets[fi],
			)

			if err := appendUTFValue(
				&shared, &stringsData, &byteArray, f.value,
			); err != nil {
				return nil, err
			}
		} else {
			shared = append(shared, f.value.typ|(2<<5))
			shared = binary.BigEndian.AppendUint32(
				shared, nameOffsets[fi],
			)
		}
	}

	// Then: generate row data in row-major order.
	for _, p := range pages {
		for fi := range fields {
			if common[fi] {
				continue
			}

			if err := appendUTFValue(
				&unique, &stringsData, &byteArray,
				p.fields[fi].value,
			); err != nil {
				return nil, fmt.Errorf(
					"field %s: %w",
					fields[fi].name, err,
				)
			}
		}
	}

	if len(unique)%len(pages) != 0 {
		return nil, fmt.Errorf("internal @UTF unique array is not evenly divisible by page count")
	}
	uniqueOffset := 24 + len(shared)
	stringsOffset := uniqueOffset + len(unique)
	byteArrayOffset := stringsOffset + len(stringsData)
	payloadSize := 24 + len(shared) + len(unique) + len(stringsData) + len(byteArray)
	if payloadSize > int(^uint32(0)) {
		return nil, fmt.Errorf("@UTF table too large")
	}

	out := make([]byte, 0, 8+payloadSize)
	out = append(out, '@', 'U', 'T', 'F')
	out = binary.BigEndian.AppendUint32(out, uint32(payloadSize))
	out = binary.BigEndian.AppendUint32(out, uint32(uniqueOffset))
	out = binary.BigEndian.AppendUint32(out, uint32(stringsOffset))
	out = binary.BigEndian.AppendUint32(out, uint32(byteArrayOffset))
	out = binary.BigEndian.AppendUint32(out, uint32(pageNameOffset))
	out = binary.BigEndian.AppendUint16(out, uint16(len(fields)))
	out = binary.BigEndian.AppendUint16(out, uint16(len(unique)/len(pages)))
	out = binary.BigEndian.AppendUint32(out, uint32(len(pages)))
	out = append(out, shared...)
	out = append(out, unique...)
	out = append(out, stringsData...)
	out = append(out, byteArray...)
	return out, nil
}

func appendUTFValue(dst *[]byte, stringsData *[]byte, byteArray *[]byte, v utfValue) error {
	switch v.typ {
	case utfI8:
		*dst = append(*dst, byte(int8(v.i64)))
	case utfU8:
		*dst = append(*dst, byte(v.i64))
	case utfI16:
		*dst = binary.BigEndian.AppendUint16(*dst, uint16(int16(v.i64)))
	case utfU16:
		*dst = binary.BigEndian.AppendUint16(*dst, uint16(v.i64))
	case utfI32:
		*dst = binary.BigEndian.AppendUint32(*dst, uint32(int32(v.i64)))
	case utfU32:
		*dst = binary.BigEndian.AppendUint32(*dst, uint32(v.i64))
	case utfI64:
		*dst = binary.BigEndian.AppendUint64(*dst, uint64(v.i64))
	case utfU64:
		*dst = binary.BigEndian.AppendUint64(*dst, uint64(v.i64))
	case utfF32:
		return fmt.Errorf("F32 not implemented")
	case utfString:
		offset := uint32(len(*stringsData))
		*stringsData = append(*stringsData, []byte(v.s)...)
		*stringsData = append(*stringsData, 0)
		*dst = binary.BigEndian.AppendUint32(*dst, offset)
	case utfBytes:
		start := uint32(len(*byteArray))
		*byteArray = append(*byteArray, v.b...)
		end := uint32(len(*byteArray))
		*dst = binary.BigEndian.AppendUint32(*dst, start)
		*dst = binary.BigEndian.AppendUint32(*dst, end)
	default:
		return fmt.Errorf("unsupported @UTF type 0x%02x", v.typ)
	}
	return nil
}
