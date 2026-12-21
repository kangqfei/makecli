package skillgithub

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
)

type object struct {
	kind plumbing.ObjectType
	data []byte
}
type objects map[plumbing.Hash]object

func (s *session) fetch(ctx context.Context, ids []string, trees bool) (objects, error) {
	args := []string{"no-progress", "ofs-delta"}
	if trees {
		args = append(args, "deepen 1", "filter blob:none")
	}
	for _, id := range ids {
		args = append(args, "want "+id)
	}
	args = append(args, "done")
	data, err := s.exchange(ctx, "fetch", args...)
	if err != nil {
		return nil, err
	}
	// Remove the v2 section headers and sideband channel bytes in place.
	raw := data[:0]
	pack := false
	err = packets(data, func(b []byte) error {
		if !pack {
			line := strings.TrimSpace(string(b))
			switch {
			case line == "packfile":
				pack = true
			case line == "shallow-info", strings.HasPrefix(line, "shallow "):
			default:
				return ErrProtocol
			}
			return nil
		}
		switch b[0] {
		case 1:
			raw = append(raw, b[1:]...)
		case 2: // progress is never exposed to the caller
		default:
			return ErrProtocol
		}
		return nil
	})
	if err != nil || !pack {
		return nil, ErrProtocol
	}
	return decodePack(ctx, raw, trees)
}

// No thin packs: delta bases must belong to this response. Budget both the
// inflated delta instructions and reconstructed objects before allocating.
func decodePack(ctx context.Context, raw []byte, trees bool) (objects, error) {
	scan := packfile.NewScanner(bytes.NewReader(raw))
	_, count, err := scan.Header()
	if err != nil || count == 0 {
		return nil, ErrProtocol
	}
	if count > 50000 || !trees && count > 256 {
		return nil, ErrLimit
	}
	index := objects{}
	offsets := map[int64]object{}
	budget := int64(48 << 20)
	for range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, err := scan.NextObjectHeader()
		if err != nil {
			return nil, ErrProtocol
		}
		if h.Length < 0 || h.Length > 8<<20 || h.Length > budget {
			return nil, ErrLimit
		}
		budget -= h.Length
		var buf bytes.Buffer
		n, _, err := scan.NextObject(&buf)
		if err != nil || n != h.Length {
			return nil, ErrProtocol
		}
		obj := object{h.Type, buf.Bytes()}
		if h.Type == plumbing.OFSDeltaObject || h.Type == plumbing.REFDeltaObject {
			base := offsets[h.OffsetReference]
			if h.Type == plumbing.REFDeltaObject {
				base = index[h.Reference]
			}
			_, skip := binary.Uvarint(obj.data)
			if skip <= 0 || base.kind == plumbing.InvalidObject {
				return nil, ErrProtocol
			}
			size, k := binary.Uvarint(obj.data[skip:])
			if k <= 0 || size > 8<<20 || size > uint64(budget) {
				return nil, ErrLimit
			}
			budget -= int64(size)
			obj.kind = base.kind
			obj.data, err = packfile.PatchDelta(base.data, obj.data)
			if err != nil || uint64(len(obj.data)) != size {
				return nil, ErrProtocol
			}
		}
		if trees {
			if obj.kind != plumbing.CommitObject && obj.kind != plumbing.TreeObject {
				return nil, ErrProtocol
			}
		} else if obj.kind != plumbing.BlobObject {
			return nil, ErrProtocol
		}
		offsets[h.Offset] = obj
		index[plumbing.ComputeHash(obj.kind, obj.data)] = obj
	}
	if _, err := scan.Checksum(); err != nil {
		return nil, ErrProtocol
	}
	return index, nil
}
