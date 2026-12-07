package core

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Built-in kinds are listed and watched in protobuf, which the API server
// encodes and core decodes faster than JSON, and which is smaller on the wire.
// Custom resources and Table responses have no protobuf form and stay JSON.
const (
	pbMediaType = "application/vnd.kubernetes.protobuf"
	// pbAccept falls back to JSON, which every server serves.
	pbAccept = pbMediaType + ", application/json"
)

// pbMagic starts every enveloped protobuf object the API server sends.
var pbMagic = []byte{'k', '8', 's', 0}

// isProtobuf reports whether a response Content-Type is protobuf.
func isProtobuf(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == pbMediaType
}

// pbReader reads protobuf wire format from a stream.
type pbReader struct {
	r *bufio.Reader
	// n counts the bytes read, so that nested messages can be bounded.
	n int64
}

func (p *pbReader) ReadByte() (byte, error) {
	b, err := p.r.ReadByte()
	if err == nil {
		p.n++
	}
	return b, err
}

func (p *pbReader) varint() (uint64, error) {
	return binary.ReadUvarint(p)
}

// field reads the next field header. It returns io.EOF at a clean end.
func (p *pbReader) field() (num int, wire int, err error) {
	v, err := p.varint()
	if err != nil {
		return 0, 0, err
	}
	return int(v >> 3), int(v & 7), nil
}

// bytes reads a length-delimited value.
func (p *pbReader) bytes() ([]byte, error) {
	l, err := p.varint()
	if err != nil {
		return nil, unexpected(err)
	}
	if l > 1<<30 {
		return nil, fmt.Errorf("protobuf field of %d bytes", l)
	}
	b := make([]byte, l)
	n, err := io.ReadFull(p.r, b)
	p.n += int64(n)
	return b, unexpected(err)
}

// skip discards a value of the given wire type.
func (p *pbReader) skip(wire int) error {
	var n int64
	switch wire {
	case 0:
		_, err := p.varint()
		return unexpected(err)
	case 1:
		n = 8
	case 2:
		l, err := p.varint()
		if err != nil {
			return unexpected(err)
		}
		n = int64(l)
	case 5:
		n = 4
	default:
		return fmt.Errorf("protobuf wire type %d", wire)
	}
	d, err := io.CopyN(io.Discard, p.r, n)
	p.n += d
	return unexpected(err)
}

func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// decodePBList reads an enveloped protobuf list from r and calls item with
// the protobuf bytes of each item as it arrives, so that a page is never held
// in memory as a whole. Item bytes are not reused after item returns.
func decodePBList(r io.Reader, item func(raw []byte) error) (metav1.ListMeta, error) {
	var meta metav1.ListMeta
	pr := &pbReader{r: bufio.NewReaderSize(r, 64<<10)}
	var magic [4]byte
	if _, err := io.ReadFull(pr.r, magic[:]); err != nil || !bytes.Equal(magic[:], pbMagic) {
		return meta, fmt.Errorf("not a protobuf object")
	}
	pr.n = 4
	// The envelope is a runtime.Unknown: 1 typeMeta, 2 raw, 3 contentEncoding, 4 contentType.
	for {
		num, wire, err := pr.field()
		if errors.Is(err, io.EOF) {
			return meta, nil
		}
		if err != nil {
			return meta, err
		}
		if num != 2 || wire != 2 {
			if err := pr.skip(wire); err != nil {
				return meta, err
			}
			continue
		}
		l, err := pr.varint()
		if err != nil {
			return meta, unexpected(err)
		}
		// The list message: 1 metadata, 2 items.
		end := pr.n + int64(l)
		for pr.n < end {
			num, wire, err := pr.field()
			if err != nil {
				return meta, unexpected(err)
			}
			switch {
			case num == 1 && wire == 2:
				b, err := pr.bytes()
				if err != nil {
					return meta, err
				}
				if err := meta.Unmarshal(b); err != nil {
					return meta, err
				}
			case num == 2 && wire == 2:
				b, err := pr.bytes()
				if err != nil {
					return meta, err
				}
				if err := item(b); err != nil {
					return meta, err
				}
			default:
				if err := pr.skip(wire); err != nil {
					return meta, err
				}
			}
		}
		if pr.n != end {
			return meta, fmt.Errorf("protobuf list overran its length")
		}
	}
}

// unwrapPB returns the object bytes inside an enveloped protobuf object.
func unwrapPB(raw []byte) ([]byte, error) {
	if !bytes.HasPrefix(raw, pbMagic) {
		return nil, fmt.Errorf("not a protobuf object")
	}
	var unk runtime.Unknown
	if err := unk.Unmarshal(raw[len(pbMagic):]); err != nil {
		return nil, err
	}
	if unk.ContentEncoding != "" {
		return nil, fmt.Errorf("protobuf object with content encoding %q", unk.ContentEncoding)
	}
	return unk.Raw, nil
}

// pbObjectMeta returns the metadata of a protobuf-encoded built-in object,
// which every built-in kind holds in field 1.
func pbObjectMeta(raw []byte) (metav1.ObjectMeta, error) {
	var meta metav1.ObjectMeta
	pr := &pbReader{r: bufio.NewReader(bytes.NewReader(raw))}
	for {
		num, wire, err := pr.field()
		if errors.Is(err, io.EOF) {
			return meta, nil
		}
		if err != nil {
			return meta, err
		}
		if num == 1 && wire == 2 {
			b, err := pr.bytes()
			if err != nil {
				return meta, err
			}
			return meta, meta.Unmarshal(b)
		}
		if err := pr.skip(wire); err != nil {
			return meta, err
		}
	}
}

// watchEvent is one decoded watch event. For protobuf streams Object holds
// the object's protobuf bytes without the envelope; for JSON its JSON.
type watchEvent struct {
	Type   string
	Object []byte
	PB     bool
}

// watchDecoder reads watch events in JSON or in length-delimited protobuf frames.
type watchDecoder struct {
	pb   bool
	json *json.Decoder
	r    *bufio.Reader
}

func newWatchDecoder(body io.Reader, contentType string) *watchDecoder {
	if isProtobuf(contentType) {
		return &watchDecoder{pb: true, r: bufio.NewReaderSize(body, 32<<10)}
	}
	return &watchDecoder{json: json.NewDecoder(body)}
}

// next returns the next event, or io.EOF when the stream ended cleanly.
func (d *watchDecoder) next() (watchEvent, error) {
	if !d.pb {
		var ev struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := d.json.Decode(&ev); err != nil {
			return watchEvent{}, err
		}
		return watchEvent{Type: ev.Type, Object: ev.Object}, nil
	}
	var hdr [4]byte
	if _, err := io.ReadFull(d.r, hdr[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return watchEvent{}, err
		}
		return watchEvent{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > 1<<30 {
		return watchEvent{}, fmt.Errorf("watch frame of %d bytes", n)
	}
	frame := make([]byte, n)
	if _, err := io.ReadFull(d.r, frame); err != nil {
		return watchEvent{}, unexpected(err)
	}
	// Frames may carry the envelope; the event inside is a metav1.WatchEvent.
	if bytes.HasPrefix(frame, pbMagic) {
		inner, err := unwrapPB(frame)
		if err != nil {
			return watchEvent{}, err
		}
		frame = inner
	}
	var ev metav1.WatchEvent
	if err := ev.Unmarshal(frame); err != nil {
		return watchEvent{}, err
	}
	obj, err := unwrapPB(ev.Object.Raw)
	if err != nil {
		return watchEvent{}, err
	}
	return watchEvent{Type: ev.Type, Object: obj, PB: true}, nil
}

// eventRV returns the resourceVersion of a watch event's object.
func (e watchEvent) rv() string {
	if !e.PB {
		return extractRV(e.Object)
	}
	meta, err := pbObjectMeta(e.Object)
	if err != nil {
		return ""
	}
	return meta.ResourceVersion
}

// status decodes the metav1.Status of an ERROR event.
func (e watchEvent) status() metav1.Status {
	var st metav1.Status
	if e.PB {
		_ = st.Unmarshal(e.Object)
	} else {
		_ = json.Unmarshal(e.Object, &st)
	}
	return st
}

// decodeJSONList reads a JSON list or Table from r. It decodes the list
// metadata and the Table column definitions, and calls item with each element
// of items or rows as it arrives, so that a page is never held in memory as a
// whole. Column definitions precede rows in the server's output.
func decodeJSONList(r io.Reader, cols *[]metav1.TableColumnDefinition, item func(raw []byte) error) (metav1.ListMeta, error) {
	var meta metav1.ListMeta
	dec := json.NewDecoder(r)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return meta, fmt.Errorf("list response is not a JSON object")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return meta, err
		}
		key, _ := t.(string)
		switch key {
		case "metadata":
			if err := dec.Decode(&meta); err != nil {
				return meta, err
			}
		case "columnDefinitions":
			var defs []metav1.TableColumnDefinition
			if err := dec.Decode(&defs); err != nil {
				return meta, err
			}
			if cols != nil {
				*cols = defs
			}
		case "items", "rows":
			t, err := dec.Token()
			if err != nil {
				return meta, err
			}
			if t == nil {
				continue
			}
			if t != json.Delim('[') {
				return meta, fmt.Errorf("list %s is not an array", key)
			}
			for dec.More() {
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return meta, err
				}
				if err := item(raw); err != nil {
					return meta, err
				}
			}
			if _, err := dec.Token(); err != nil {
				return meta, err
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return meta, err
			}
		}
	}
	return meta, nil
}
