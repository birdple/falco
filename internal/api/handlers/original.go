package handlers

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/birdple/falco/internal/pkg/logger"
	"github.com/birdple/falco/internal/storage"
)

// singleRange handles one closed, open-ended or suffix byte range. Unknown
// units and multi-range requests can be ignored and served in full.
func singleRange(header string, size int64) (start, length int64, requested bool) {
	unit, value, ok := strings.Cut(header, "=")
	if !ok || !strings.EqualFold(unit, "bytes") || strings.Contains(value, ",") || size < 0 {
		return 0, 0, false
	}
	left, right, ok := strings.Cut(strings.TrimSpace(value), "-")
	if !ok || size == 0 {
		return 0, 0, true
	}
	if left == "" {
		n, err := strconv.ParseUint(right, 10, 63)
		if err != nil || n == 0 {
			return 0, 0, true
		}
		length = min(size, int64(n))
		return size - length, length, true
	}
	first, err := strconv.ParseUint(left, 10, 63)
	if err != nil || int64(first) >= size {
		return 0, 0, true
	}
	start = int64(first)
	if right == "" {
		return start, size - start, true
	}
	last, err := strconv.ParseUint(right, 10, 63)
	if err != nil || last < first {
		return 0, 0, true
	}
	return start, min(size-1, int64(last)) - start + 1, true
}

func (h *Handler) deliverRaw(w http.ResponseWriter, r *http.Request, req deliveryRequest) *fetchError {
	m := withRequestedTTL(req.original, req.params)
	tag := representationTag(m)
	ranges, ok := req.storageBackend.(storage.RangeReader)
	native := ok && m.ChecksumSHA256 != ""
	unchanged := notModified(r, tag, m.CreatedAt)
	if r.Method == http.MethodHead || unchanged {
		h.imageHeaders(w, r, m)
		if native {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		if unchanged {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		if m.Size >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(m.Size, 10))
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}
	if native {
		start, length, requested := singleRange(r.Header.Get("Range"), m.Size)
		condition := r.Header.Get("If-Range")
		if requested && (condition == "" || condition == tag || (m.CreatedAt.Unix() > 0 && condition == m.CreatedAt.UTC().Format(http.TimeFormat))) {
			if length == 0 {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", m.Size))
				return &fetchError{http.StatusRequestedRangeNotSatisfiable, "INVALID_RANGE", "Requested range is not satisfiable"}
			}
			reader, actual, err := ranges.RetrieveRange(r.Context(), req.storageKey, start, length)
			switch {
			case errors.Is(err, storage.ErrUnsupportedOperation):
				native = false
			case err != nil:
				return retrieveFailure(err)
			default:
				defer func() { _ = reader.Close() }()
				if !sameRepresentation(m, actual) {
					return versionChanged
				}
				h.imageHeaders(w, r, m)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, m.Size))
				w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
				w.WriteHeader(http.StatusPartialContent)
				if _, err := io.CopyN(w, reader, length); err != nil {
					logger.Warn().Err(err).Msg("Partial range response")
					panic(http.ErrAbortHandler)
				}
				return nil
			}
		}
	}
	reader, actual, fe := h.retrieveOriginal(r.Context(), req)
	if fe != nil {
		return fe
	}
	defer func() { _ = reader.Close() }()
	if !sameRepresentation(m, actual) {
		return versionChanged
	}
	if native {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	h.serveImage(w, r, reader, m)
	return nil
}
