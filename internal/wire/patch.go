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
	size, err := measurePatchVarint(raw, path[:], 1)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(f.Prefix), len(f.Prefix)+size)
	copy(out, f.Prefix)
	return appendPatchVarint(out, raw, path[:], 1), nil
}

func measurePatchVarint(data []byte, path []protowire.Number, value uint64) (int, error) {
	if len(path) == 1 {
		return len(data) + protowire.SizeTag(path[0]) + protowire.SizeVarint(value), nil
	}
	total := 0
	found := false
	for len(data) > 0 {
		num, kind, n := protowire.ConsumeTag(data)
		if n < 0 {
			return 0, errors.New("invalid protobuf tag")
		}
		size := protowire.ConsumeFieldValue(num, kind, data[n:])
		if size < 0 {
			return 0, errors.New("invalid protobuf value")
		}
		if num == path[0] && kind == protowire.BytesType {
			body, consumed := protowire.ConsumeBytes(data[n:])
			if consumed < 0 {
				return 0, errors.New("invalid protobuf message")
			}
			childSize, err := measurePatchVarint(body, path[1:], value)
			if err != nil {
				return 0, err
			}
			total += protowire.SizeTag(num) + protowire.SizeVarint(uint64(childSize)) + childSize
			found = true
		} else {
			total += n + size
		}
		data = data[n+size:]
	}
	if !found {
		childSize, err := measurePatchVarint(nil, path[1:], value)
		if err != nil {
			return 0, err
		}
		total += protowire.SizeTag(path[0]) + protowire.SizeVarint(uint64(childSize)) + childSize
	}
	return total, nil
}

func appendPatchVarint(dst, data []byte, path []protowire.Number, value uint64) []byte {
	if len(path) == 1 {
		dst = append(dst, data...)
		dst = protowire.AppendTag(dst, path[0], protowire.VarintType)
		return protowire.AppendVarint(dst, value)
	}
	found := false
	for len(data) > 0 {
		num, kind, n := protowire.ConsumeTag(data)
		size := protowire.ConsumeFieldValue(num, kind, data[n:])
		if num == path[0] && kind == protowire.BytesType {
			body, _ := protowire.ConsumeBytes(data[n:])
			childSize, _ := measurePatchVarint(body, path[1:], value)
			dst = protowire.AppendTag(dst, num, kind)
			dst = protowire.AppendVarint(dst, uint64(childSize))
			dst = appendPatchVarint(dst, body, path[1:], value)
			found = true
		} else {
			dst = append(dst, data[:n+size]...)
		}
		data = data[n+size:]
	}
	if !found {
		childSize, _ := measurePatchVarint(nil, path[1:], value)
		dst = protowire.AppendTag(dst, path[0], protowire.BytesType)
		dst = protowire.AppendVarint(dst, uint64(childSize))
		dst = appendPatchVarint(dst, nil, path[1:], value)
	}
	return dst
}
