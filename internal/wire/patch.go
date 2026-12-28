package wire

import (
	"errors"

	"google.golang.org/protobuf/encoding/protowire"
)

// EnableApproval changes only the approval leaf; all unrelated wire bytes,
// including duplicate fields and unknown extensions, remain in their original form.
func EnableApproval(f Frame) ([]byte, error) {
	var field protowire.Number
	switch f.Kind() {
	case "TextInput":
		field = 2
	case "VoiceInput":
		field = 3
	case "SpeechInput":
		field = 18
	default:
		return nil, errors.New("not an Alice input")
	}
	path := [5]protowire.Number{1, field, 3, 17, 4}
	raw := f.Raw[len(f.Prefix):]
	var sizeBuf [16]int
	size, sizes, err := measurePatchVarint(raw, path[:], 1, sizeBuf[:0])
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(f.Prefix), len(f.Prefix)+size)
	copy(out, f.Prefix)
	out, _ = appendPatchVarint(out, raw, path[:], 1, sizes, 0)
	return out, nil
}

func measurePatchVarint(data []byte, path []protowire.Number, value uint64, sizes []int) (int, []int, error) {
	if len(path) == 1 {
		return len(data) + protowire.SizeTag(path[0]) + protowire.SizeVarint(value), sizes, nil
	}
	total := 0
	found := false
	for len(data) > 0 {
		num, kind, n := protowire.ConsumeTag(data)
		if n < 0 {
			return 0, sizes, errors.New("invalid protobuf tag")
		}
		size := protowire.ConsumeFieldValue(num, kind, data[n:])
		if size < 0 {
			return 0, sizes, errors.New("invalid protobuf value")
		}
		if num == path[0] && kind == protowire.BytesType {
			body, consumed := protowire.ConsumeBytes(data[n:])
			if consumed < 0 {
				return 0, sizes, errors.New("invalid protobuf message")
			}
			slot := len(sizes)
			sizes = append(sizes, 0)
			var childSize int
			var err error
			childSize, sizes, err = measurePatchVarint(body, path[1:], value, sizes)
			if err != nil {
				return 0, sizes, err
			}
			sizes[slot] = childSize
			total += protowire.SizeTag(num) + protowire.SizeVarint(uint64(childSize)) + childSize
			found = true
		} else {
			total += n + size
		}
		data = data[n+size:]
	}
	if !found {
		slot := len(sizes)
		sizes = append(sizes, 0)
		var childSize int
		var err error
		childSize, sizes, err = measurePatchVarint(nil, path[1:], value, sizes)
		if err != nil {
			return 0, sizes, err
		}
		sizes[slot] = childSize
		total += protowire.SizeTag(path[0]) + protowire.SizeVarint(uint64(childSize)) + childSize
	}
	return total, sizes, nil
}

func appendPatchVarint(dst, data []byte, path []protowire.Number, value uint64, sizes []int, idx int) ([]byte, int) {
	if len(path) == 1 {
		dst = append(dst, data...)
		dst = protowire.AppendTag(dst, path[0], protowire.VarintType)
		return protowire.AppendVarint(dst, value), idx
	}
	found := false
	copyStart := 0
	pos := 0
	for pos < len(data) {
		num, kind, n := protowire.ConsumeTag(data[pos:])
		size := protowire.ConsumeFieldValue(num, kind, data[pos+n:])
		if num == path[0] && kind == protowire.BytesType {
			if pos > copyStart {
				dst = append(dst, data[copyStart:pos]...)
			}
			body, _ := protowire.ConsumeBytes(data[pos+n:])
			childSize := sizes[idx]
			idx++
			dst = protowire.AppendTag(dst, num, kind)
			dst = protowire.AppendVarint(dst, uint64(childSize))
			dst, idx = appendPatchVarint(dst, body, path[1:], value, sizes, idx)
			found = true
			copyStart = pos + n + size
		}
		pos += n + size
	}
	if pos > copyStart {
		dst = append(dst, data[copyStart:pos]...)
	}
	if !found {
		childSize := sizes[idx]
		idx++
		dst = protowire.AppendTag(dst, path[0], protowire.BytesType)
		dst = protowire.AppendVarint(dst, uint64(childSize))
		dst, idx = appendPatchVarint(dst, nil, path[1:], value, sizes, idx)
	}
	return dst, idx
}
