//go:build !fixture

package main

import (
	"bytes"
	"errors"
	"google.golang.org/protobuf/encoding/protowire"
	"strconv"
	"time"
)

/* frame follows the binary Header and Frame schema in SDK ws/pbbp2.pb.go.
 * Preserve header values when acknowledging the same sequence and log ID. */
type frame struct {
	seq, log, service, method uint64
	headers                   map[string]string
	payload                   []byte
	extra                     []byte
}

var errFrame = errors.New("invalid Feishu connection frame")

func field(dst []byte, n protowire.Number, p []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(dst, n, protowire.BytesType), p)
}

func (f frame) encode() []byte {
	var data []byte
	for j, v := range []uint64{f.seq, f.log, f.service, f.method} {
		data = protowire.AppendVarint(protowire.AppendTag(data, protowire.Number(j+1), protowire.VarintType), v)
	}
	for k, v := range f.headers {
		data = field(data, 5, field(field(nil, 1, []byte(k)), 2, []byte(v)))
	}
	if f.payload != nil {
		data = field(data, 8, f.payload)
	}
	return append(data, f.extra...)
}

func parseHeader(data []byte) (string, string, error) {
	var key, val string
	for len(data) > 0 {
		n, t, k := protowire.ConsumeTag(data)
		if k < 0 || t != protowire.BytesType {
			return "", "", errFrame
		}
		s, l := protowire.ConsumeString(data[k:])
		if l < 0 {
			return "", "", errFrame
		}
		switch n {
		case 1:
			key = s
		case 2:
			val = s
		}
		data = data[k+l:]
	}
	if key == "" {
		return "", "", errFrame
	}
	return key, val, nil
}

func decodeFrame(data []byte) (frame, error) {
	f := frame{headers: map[string]string{}}
	required := uint8(0)
	for len(data) > 0 {
		n, t, k := protowire.ConsumeTag(data)
		if k < 0 {
			return f, errFrame
		}
		l := protowire.ConsumeFieldValue(n, t, data[k:])
		if l < 0 {
			return f, errFrame
		}
		switch n {
		case 1, 2, 3, 4:
			if t != protowire.VarintType {
				return f, errFrame
			}
			v, _ := protowire.ConsumeVarint(data[k:])
			required |= 1 << (n - 1)
			switch n {
			case 1:
				f.seq = v
			case 2:
				f.log = v
			case 3:
				f.service = v
			case 4:
				f.method = v
			}
		case 5, 8:
			if t != protowire.BytesType {
				return f, errFrame
			}
			v, _ := protowire.ConsumeBytes(data[k:])
			if n == 8 {
				f.payload = v
			} else {
				key, val, err := parseHeader(v)
				if err != nil {
					return f, err
				}
				f.headers[key] = val
			}
		default:
			f.extra = append(f.extra, data[:k+l]...)
		}
		data = data[k+l:]
	}
	if required != 15 {
		return f, errFrame
	}
	return f, nil
}

type fragments struct {
	deadline time.Time
	size     int
	parts    [][]byte
}

/* assemble limits both per-message and simultaneous partial payloads. */
func assemble(cache map[string]*fragments, f frame) ([]byte, error) {
	n, err := strconv.Atoi(f.headers["sum"])
	if f.headers["sum"] == "" || n == 1 {
		return f.payload, nil
	}
	if err != nil || n < 2 || n > 256 {
		return nil, errFrame
	}
	seq, err := strconv.Atoi(f.headers["seq"])
	id := f.headers["message_id"]
	if err != nil || seq < 0 || seq >= n || id == "" {
		return nil, errFrame
	}
	now := time.Now()
	for id, q := range cache {
		if !now.Before(q.deadline) {
			delete(cache, id)
		}
	}
	q := cache[id]
	if q == nil {
		if len(cache) >= 16 {
			return nil, errFrame
		}
		q = &fragments{deadline: now.Add(5 * time.Second), parts: make([][]byte, n)}
		cache[id] = q
	}
	if len(q.parts) != n {
		return nil, errFrame
	}
	q.size += len(f.payload) - len(q.parts[seq])
	if q.size > maxFrame {
		return nil, errFrame
	}
	q.parts[seq] = f.payload
	for _, s := range q.parts {
		if len(s) == 0 {
			return nil, nil
		}
	}
	delete(cache, id)
	return bytes.Join(q.parts, nil), nil
}
