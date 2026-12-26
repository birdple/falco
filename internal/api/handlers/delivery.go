package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/birdple/falco/internal/api/utils"
	"github.com/birdple/falco/internal/pkg/hashutil"
	"github.com/birdple/falco/internal/pkg/logger"
	"github.com/birdple/falco/internal/pkg/metrics"
	"github.com/birdple/falco/internal/processor"
	"github.com/birdple/falco/internal/security"
	"github.com/birdple/falco/internal/storage"
)

// hmacRequireExpiry reads HMAC_REQUIRE_EXPIRY from the environment. It has no
// default: when missing or unparseable it returns an error, and the caller
// rejects the request rather than picking a value.
func hmacRequireExpiry() (bool, error) {
	raw := strings.TrimSpace(os.Getenv("HMAC_REQUIRE_EXPIRY"))
	if raw == "" {
		return false, errors.New("HMAC_REQUIRE_EXPIRY is not set")
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("HMAC_REQUIRE_EXPIRY invalid: %w", err)
	}
	return v, nil
}

// HandleDelivery handles image delivery requests with optional transformations
func (h *Handler) HandleDelivery(w http.ResponseWriter, r *http.Request) {
	// Parsed once for the whole handler: r.URL.Query() reparses RawQuery from
	// scratch on every call, and it is consulted 16 times below.
	query := r.URL.Query()

	imageID, extFormat, idErr := resolveImageID(r)
	if idErr != nil {
		h.sendError(w, http.StatusBadRequest, idErr.code, idErr.message)
		return
	}

	authorized, r := h.authorizeDelivery(w, r, query)
	if !authorized {
		return
	}

	// Get storage, bucket, and directory parameters
	storageName := query.Get("storage")
	bucket := utils.QueryParam(query, "b", "bucket")
	directory := utils.QueryParam(query, "d", "dir", "directory")

	directory = utils.NormalizeDirectoryPath(directory)
	if err := utils.ValidateDirectoryPath(directory); err != nil {
		h.sendError(w, http.StatusBadRequest, "INVALID_DIRECTORY", fmt.Sprintf("Invalid directory path: %v", err))
		return
	}

	storageKey := utils.BuildStorageKey(directory, imageID)
	namespace := h.backendNamespace(storageName, bucket)

	storageBackend, err := h.getStorageBackendScoped(r, storageName, bucket)
	if err != nil {
		h.sendStorageBackendError(w, err)
		return
	}

	params, paramErr := h.parseDeliveryParams(query, extFormat)
	if paramErr != nil {
		h.sendError(w, http.StatusBadRequest, paramErr.code, paramErr.message)
		return
	}

	req := deliveryRequest{
		storageBackend: storageBackend,
		namespace:      namespace,
		storageKey:     storageKey,
		imageID:        imageID,
		params:         params,
		metrics:        metrics.Default(),
	}

	// Resolve again once if a write raced the metadata and body reads.
	for attempt := 0; attempt < 2; attempt++ {
		fe := h.deliverVersion(w, r, req)
		if fe == nil || r.Context().Err() != nil {
			return
		}
		if fe == versionChanged && attempt == 0 {
			continue
		}
		h.sendError(w, fe.status, fe.code, fe.message)
		return
	}
}

type deliveryRequest struct {
	storageBackend                 storage.StorageBackend
	namespace, storageKey, imageID string
	params                         *processor.ProcessingParams
	metrics                        *metrics.Metrics
	original                       *storage.ImageMetadata
	overlayVersion                 string
}

var versionChanged = &fetchError{http.StatusServiceUnavailable, "OBJECT_CHANGED", "The object changed while being read, retry later"}

func (h *Handler) deliverVersion(w http.ResponseWriter, r *http.Request, req deliveryRequest) *fetchError {
	ctx := r.Context()
	meta, err := req.storageBackend.Stat(ctx, req.storageKey)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return retrieveFailure(err)
	}
	if meta == nil {
		return retrieveFailure(storage.ErrStorageUnavailable)
	}
	req.original = meta
	if !utils.IsImageContentType(meta.ContentType) || (!wantsTransformation(req.params) && !needsReencode(req.params, meta)) {
		return h.deliverRaw(w, r, req)
	}
	if meta.Size > h.maxSourceBytes() {
		return sourceTooLarge()
	}
	params := *req.params
	params.Format = h.resolveOutputFormat(params.Format)
	req.params = &params
	version, fe := h.watermarkVersion(ctx, req)
	if fe != nil {
		return fe
	}
	req.overlayVersion = version
	source := representationTag(meta)
	key := ""
	// Without a trustworthy identity (e.g. legacy filesystem sidecars), never
	// share a mutable name between requests or reuse an unverifiable render.
	if source != "" && (params.WatermarkSource == "" || version != "") {
		recipe := h.imageProcessor.GenerateCacheKey(cacheObjectKey(req.namespace, req.storageKey), &params)
		key = recipe + ":" + hashutil.GenerateSHA256([]byte(strings.Join([]string{source, meta.ContentType, meta.Format, version}, "\x00")))
		if data, ok := h.imageProcessor.GetFromCache(key); ok {
			h.serveBytes(w, r, data, h.buildCachedMetadata(req.imageID, &params, len(data)))
			return nil
		}
	}
	work := func(workCtx context.Context) (any, error) { return h.fetchAndProcess(workCtx, req, key) }
	var value any
	if key == "" {
		value, err = work(ctx)
	} else {
		value, err = h.sf.Do(ctx, key, work)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if fe, ok := errors.AsType[*fetchError](err); ok {
			return fe
		}
		return retrieveFailure(err)
	}
	result := value.(*deliveryResult)
	out := *result.meta
	out.MaxAge, out.SMaxAge = params.MaxAge, params.SMaxAge
	h.serveBytes(w, r, result.data, &out)
	return nil
}

func sourceTooLarge() *fetchError {
	return &fetchError{http.StatusUnprocessableEntity, "SOURCE_TOO_LARGE", "Stored source exceeds the processing limit"}
}

// withRequestedTTL lets ?maxage= / ?smaxage= override the stored TTLs on the
// streaming path, as they do on every rendered response. The stored metadata
// is copied, not modified.
func withRequestedTTL(metadata *storage.ImageMetadata, params *processor.ProcessingParams) *storage.ImageMetadata {
	if params.MaxAge <= 0 && params.SMaxAge <= 0 {
		return metadata
	}
	out := *metadata
	if params.MaxAge > 0 {
		out.MaxAge = params.MaxAge
	}
	if params.SMaxAge > 0 {
		out.SMaxAge = params.SMaxAge
	}
	return &out
}

// needsReencode reports whether an untransformed image still has to go through
// the encoder: another format was asked for, or the stored metadata is too
// incomplete to serve the bytes with an honest Content-Type.
func needsReencode(params *processor.ProcessingParams, metadata *storage.ImageMetadata) bool {
	return (params.Format != "" && params.Format != metadata.Format) ||
		metadata.Format == "" || metadata.ContentType == "" ||
		metadata.ContentType == "application/octet-stream"
}

// retrieveOriginal reads the original from storage, recording the storage
// metrics, and maps a failure onto the response it deserves.
func (h *Handler) retrieveOriginal(ctx context.Context, req deliveryRequest) (io.ReadCloser, *storage.ImageMetadata, *fetchError) {
	m := req.metrics
	storageStart := time.Now()
	reader, metadata, err := req.storageBackend.Retrieve(ctx, req.storageKey)
	if err != nil {
		m.StorageOperationsTotal.WithLabelValues("retrieve", h.defaultStorageType(), "error").Inc()
		return nil, nil, retrieveFailure(err)
	}
	m.StorageOperationsTotal.WithLabelValues("retrieve", h.defaultStorageType(), "success").Inc()
	m.StorageOperationDuration.WithLabelValues("retrieve", h.defaultStorageType()).Observe(time.Since(storageStart).Seconds())
	return reader, metadata, nil
}

// retrieveFailure maps a storage error onto the response it deserves: a
// missing original is a 404, a backend the breaker has given up on is a 503 —
// a client should retry later, not report a server bug — and anything else is
// a 500.
func retrieveFailure(err error) *fetchError {
	switch {
	case errors.Is(err, context.Canceled):
		return &fetchError{http.StatusRequestTimeout, "CANCELED", "Request canceled"}
	case storage.IsNotFound(err):
		return &fetchError{http.StatusNotFound, "IMAGE_NOT_FOUND", "Image not found"}
	case storage.IsUnavailable(err):
		logger.Warn().Err(err).Msg("Storage unavailable")
		return &fetchError{http.StatusServiceUnavailable, "STORAGE_UNAVAILABLE", "Storage is temporarily unavailable"}
	default:
		logger.Error().Err(err).Msg("Failed to retrieve image")
		return &fetchError{http.StatusInternalServerError, "RETRIEVAL_ERROR", "Failed to retrieve image"}
	}
}

// processFailure maps a Process error onto a response. Running out of time —
// usually waiting for a processing slot under load — is a 503 to retry, not a
// verdict on the image; an oversized or unsupported input is the caller's.
func processFailure(err error) *fetchError {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		logger.Warn().Err(err).Msg("Image processing timed out")
		return &fetchError{http.StatusServiceUnavailable, "PROCESSING_BUSY", "Image processing is busy, retry later"}
	case errors.Is(err, processor.ErrImageTooLarge):
		return &fetchError{http.StatusUnprocessableEntity, "IMAGE_TOO_LARGE", "Image exceeds the pixel limit"}
	case errors.Is(err, processor.ErrUnsupportedInput):
		return &fetchError{http.StatusUnsupportedMediaType, "UNSUPPORTED_IMAGE", "Image format is not supported"}
	default:
		logger.Error().Err(err).Msg("Failed to process image")
		return &fetchError{http.StatusUnprocessableEntity, "PROCESSING_FAILED", "Failed to process image"}
	}
}

// deliveryResult is the singleflight.Do payload shared across every request
// waiting on the same cacheKey — must be safe to read concurrently, hence
// plain bytes rather than a one-shot io.ReadCloser.
type deliveryResult struct {
	data []byte
	meta *storage.ImageMetadata
}

// paramError is a rejected query parameter: the API error code and the message
// that goes back to the client. Carrying both lets the parsing helpers stay
// free of the ResponseWriter.
type paramError struct {
	code    string
	message string
}

// parseDeliveryParams turns the delivery query string into processing
// parameters.
//
// It is deliberately free of I/O and of the ResponseWriter: every rejection
// comes back as a paramError so the whole parameter contract can be exercised
// in a unit test without a server.
//
// Two classes of parameter, and the difference is intentional:
//
//   - the ones that change the image geometry or encoding (w, h, q, f, fit,
//     crop_*, rotate, flip, and the watermark source) reject the request when
//     malformed — silently ignoring a typo would serve an image that is not the
//     one asked for;
//   - the cosmetic and caching ones (maxage, smaxage, gravity, colour, trim,
//     padding, the watermark's placement) fall back to their default when
//     malformed, because the useful response is still the image.
//
// extFormat is the format taken from a path extension (/images/abc.webp) and
// acts as the default when no ?f= is given.
func (h *Handler) parseDeliveryParams(query url.Values, extFormat string) (*processor.ProcessingParams, *paramError) {
	params, perr := h.parseSizeAndEncoding(query, extFormat)
	if perr != nil {
		return nil, perr
	}
	if perr := parseGeometry(query, params); perr != nil {
		return nil, perr
	}
	if perr := parseWatermark(query, params); perr != nil {
		return nil, perr
	}
	h.parseCosmetics(query, params)
	return params, nil
}

// parseSizeAndEncoding reads the parameters delivery and the proxy share —
// w, h, q, f and fit — all of which reject a malformed value. The path
// extension, when there is one, is the format default.
func (h *Handler) parseSizeAndEncoding(query url.Values, extFormat string) (*processor.ProcessingParams, *paramError) {
	params := &processor.ProcessingParams{}

	if raw := utils.QueryParam(query, "w", "width"); raw != "" {
		width, err := parseDimension(raw, h.config.Processing.MaxDimensions.Width)
		if err != nil {
			return nil, &paramError{"INVALID_WIDTH", err.Error()}
		}
		params.Width = width
	}

	if raw := utils.QueryParam(query, "h", "height"); raw != "" {
		height, err := parseDimension(raw, h.config.Processing.MaxDimensions.Height)
		if err != nil {
			return nil, &paramError{"INVALID_HEIGHT", err.Error()}
		}
		params.Height = height
	}

	if raw := utils.QueryParam(query, "q", "quality"); raw != "" {
		quality, err := strconv.Atoi(raw)
		if err != nil || quality <= 0 || quality > maxQuality {
			return nil, &paramError{"INVALID_QUALITY", "Invalid quality parameter"}
		}
		params.Quality = quality
	}

	format, ok := h.parseFormat(utils.QueryParam(query, "f", "format"))
	switch {
	case !ok:
		return nil, &paramError{"INVALID_FORMAT", "Unsupported format"}
	case format != "":
		params.Format = format
	default:
		// A known extension in the path acts as the format default. This is
		// what lets a CDN cache by file extension with no query-string tricks.
		params.Format = extFormat
	}

	if raw := query.Get("fit"); raw != "" {
		if raw != FitCover && raw != FitContain && raw != FitFill {
			return nil, &paramError{"INVALID_FIT", "Invalid fit parameter"}
		}
		params.Fit = raw
	}

	// Both default to on, so the query string opts *out* rather than in.
	params.SkipAutoOrient = query.Get("orient") == "0"
	params.KeepMetadata = query.Get("meta") == "1"

	return params, nil
}

// parseGeometry reads crop, rotate and flip. Like size and encoding, a
// malformed value is a 400: guessing would serve a different image.
func parseGeometry(query url.Values, params *processor.ProcessingParams) *paramError {
	// Manual crop is all-or-nothing: an origin without a size is a request the
	// caller did not mean, and guessing a size for it would serve a different
	// image than the one asked for.
	cropX, cropY, cropW, cropH, cropErr := parseCrop(query)
	if cropErr != nil {
		return cropErr
	}
	params.CropX, params.CropY, params.CropW, params.CropH = cropX, cropY, cropW, cropH

	if raw := query.Get("rotate"); raw != "" {
		angle, err := strconv.ParseFloat(raw, 64)
		// NaN passes every range comparison, so it is rejected explicitly.
		if err != nil || !isFinite(angle) || angle < -maxRotateDegrees || angle > maxRotateDegrees {
			return &paramError{"INVALID_ROTATE", "rotate must be between -360 and 360 degrees"}
		}
		params.Rotate = angle
	}

	if raw := query.Get("flip"); raw != "" {
		if raw != FlipHorizontal && raw != FlipVertical {
			return &paramError{"INVALID_FLIP", "flip must be horizontal or vertical"}
		}
		params.Flip = raw
	}
	return nil
}

// parseWatermark reads wm / wm_url and the overlay's placement. Naming both
// sources, or a stored id that is not a valid id, is a 400; the placement
// parameters are cosmetic and fall back to their defaults.
//
// The source is only recorded here — resolving it reaches storage or the
// network, which parsing deliberately does not do.
func parseWatermark(query url.Values, params *processor.ProcessingParams) *paramError {
	wmID, wmURL := query.Get("wm"), query.Get("wm_url")
	switch {
	case wmID != "" && wmURL != "":
		return &paramError{"INVALID_WATERMARK", "wm and wm_url are mutually exclusive"}
	case wmID != "":
		// The same shape the image id itself takes: an optional directory plus
		// a final segment, validated the same way, so a watermark cannot be the
		// one path that escapes its bucket.
		wmDir, wmFinal := utils.SplitDirectoryAndID(wmID)
		wmDir = utils.NormalizeDirectoryPath(wmDir)
		if err := utils.ValidateDirectoryPath(wmDir); err != nil {
			return &paramError{"INVALID_WATERMARK", "wm has an invalid directory"}
		}
		if !utils.IsValidImageID(wmFinal) {
			return &paramError{"INVALID_WATERMARK", "wm is not a valid image id"}
		}
		params.WatermarkSource = watermarkStoredPrefix + utils.BuildStorageKey(wmDir, wmFinal)
	case wmURL != "":
		params.WatermarkSource = wmURL
	}

	params.WatermarkOpacity = floatInRange(query.Get("wm_opacity"), 0, 1, params.WatermarkOpacity)
	if raw := query.Get("wm_position"); processor.IsValidWatermarkPosition(raw) {
		params.WatermarkPosition = raw
	}
	if raw := query.Get("wm_scale"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 && v <= 1 {
			params.WatermarkScale = v
		}
	}
	return nil
}

// parseCosmetics reads the best-effort parameters: caching directives,
// gravity, colour and effects, trim and padding. A malformed value leaves the
// default in place instead of failing the request — out of range counts as
// malformed, and is not clamped: a silently clamped value is indistinguishable
// from one that worked.
func (h *Handler) parseCosmetics(query url.Values, params *processor.ProcessingParams) {
	params.MaxAge = nonNegativeInt(query.Get("maxage"), params.MaxAge)
	params.SMaxAge = nonNegativeInt(query.Get("smaxage"), params.SMaxAge)

	if raw := query.Get("gravity"); validGravities[raw] {
		params.Gravity = raw
	}

	params.Brightness = floatInRange(query.Get("brightness"), -100, 100, params.Brightness)
	params.Contrast = floatInRange(query.Get("contrast"), -100, 100, params.Contrast)
	params.Gamma = floatInRange(query.Get("gamma"), 0, 3, params.Gamma)
	params.Saturation = floatInRange(query.Get("saturation"), -100, 500, params.Saturation)
	params.Hue = int(floatInRange(query.Get("hue"), -180, 180, float64(params.Hue)))
	params.Blur = floatInRange(query.Get("blur"), 0, 100, params.Blur)
	params.Sharpen = floatInRange(query.Get("sharpen"), 0, 100, params.Sharpen)

	if query.Get("trim") == "1" {
		params.TrimEnabled = true
		if raw := query.Get("trim_threshold"); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 && v <= maxTrimThreshold {
				params.TrimThreshold = v
			}
		}
	}

	// Padding is capped per side at the configured maximum dimension: it is
	// applied after every resize limit, so an uncapped pad_top=30000 built a
	// canvas of gigabytes. The processor also checks the final pixel count.
	maxPadX, maxPadY := h.config.Processing.MaxDimensions.Width, h.config.Processing.MaxDimensions.Height
	params.PaddingTop = boundedInt(query.Get("pad_top"), maxPadY, params.PaddingTop)
	params.PaddingRight = boundedInt(query.Get("pad_right"), maxPadX, params.PaddingRight)
	params.PaddingBottom = boundedInt(query.Get("pad_bottom"), maxPadY, params.PaddingBottom)
	params.PaddingLeft = boundedInt(query.Get("pad_left"), maxPadX, params.PaddingLeft)
	// Normalised here so equivalent spellings share a cache entry; anything
	// that is not six hex digits falls back to the default white.
	params.PaddingColor, _ = processor.NormalizeHexColor(query.Get("pad_color"))
}

// parseFormat validates ?f=. It accepts the same spellings as a path
// extension — "jpg" included — and returns the canonical format name. An empty
// value is valid and returns "".
func (h *Handler) parseFormat(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if mapped, ok := AllowedImageExtensions[strings.ToLower(raw)]; ok {
		raw = mapped
	}
	if !h.imageProcessor.ValidateFormat(raw) {
		return "", false
	}
	return raw, true
}

// parseDimension parses a width or height and checks it against the configured
// ceiling. The floor exists because anything smaller is not a thumbnail, it is
// a decode plus an encode for an image nobody can see.
func parseDimension(raw string, maxValue int) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 || value > maxValue {
		return 0, errors.New("invalid parameter")
	}
	if value < MinDimensionPixels {
		return 0, fmt.Errorf("must be at least %d pixels", MinDimensionPixels)
	}
	return value, nil
}

// parseCrop reads the four manual-crop parameters as one unit.
//
// A crop is either fully specified or absent. Accepting an origin with no size
// would silently ignore half of what the caller wrote, and accepting a size
// with no origin would crop from a corner they never named.
func parseCrop(query url.Values) (x, y, w, h int, err *paramError) {
	rawX, rawY := query.Get("crop_x"), query.Get("crop_y")
	rawW, rawH := query.Get("crop_w"), query.Get("crop_h")

	if rawX == "" && rawY == "" && rawW == "" && rawH == "" {
		return 0, 0, 0, 0, nil
	}
	if rawW == "" || rawH == "" {
		return 0, 0, 0, 0, &paramError{"INVALID_CROP", "crop_w and crop_h are both required to crop"}
	}

	x, err = cropCoordinate(rawX, "crop_x")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	y, err = cropCoordinate(rawY, "crop_y")
	if err != nil {
		return 0, 0, 0, 0, err
	}

	w, err = cropExtent(rawW, "crop_w")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	h, err = cropExtent(rawH, "crop_h")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return x, y, w, h, nil
}

// cropCoordinate parses an optional non-negative crop origin.
func cropCoordinate(raw, name string) (int, *paramError) {
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, &paramError{"INVALID_CROP", name + " must be zero or a positive integer"}
	}
	return v, nil
}

// cropExtent parses a crop width or height, which unlike an origin cannot be
// zero: a zero-sized crop is an empty image, not a request.
func cropExtent(raw, name string) (int, *paramError) {
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 || v > maxCropExtent {
		return 0, &paramError{"INVALID_CROP", name + " must be a positive integer"}
	}
	return v, nil
}

// floatInRange parses an optional float and returns fallback when it is absent,
// unparseable, or outside the range the transformation accepts.
//
// Out of range is treated as malformed rather than clamped on purpose: a
// clamped value produces an image that is not the one asked for and gives the
// caller no way to notice, while the fallback at least matches what an omitted
// parameter does.
func floatInRange(raw string, low, high, fallback float64) float64 {
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || !isFinite(v) || v < low || v > high {
		return fallback
	}
	return v
}

// isFinite reports whether v is neither NaN nor ±Inf. strconv.ParseFloat
// accepts "NaN" and "Inf", and NaN slips through every < and > check.
func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// boundedInt parses an optional integer in [0, upper], returning fallback when
// it is absent, malformed or out of range. A non-positive upper means no cap.
func boundedInt(raw string, upper, fallback int) int {
	v := nonNegativeInt(raw, -1)
	if v < 0 || (upper > 0 && v > upper) {
		return fallback
	}
	return v
}

// nonNegativeInt parses an optional non-negative integer, returning fallback
// when the value is absent or malformed.
func nonNegativeInt(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
		return v
	}
	return fallback
}

// resolveImageID pulls the image id out of the path and separates the format
// hint carried by a file extension.
//
// The chi "*" wildcard can match a directory/id pair, so only the final segment
// is validated as an id; the directory part is checked separately by
// ValidateDirectoryPath.
//
// A trailing ".webp" is stripped and returned as extFormat, which then acts as
// the default when no ?f= is given — that is what lets a CDN cache the URL by
// file extension with no query-string tricks. The dot is looked for in the LAST
// segment only: a directory with a dot in its name (dir.v2/abc123) carries no
// extension and must not be rejected. A dot followed by anything that is not a
// known extension IS rejected, because guessing there would silently serve a
// different image than the one asked for.
func resolveImageID(r *http.Request) (imageID, extFormat string, err *paramError) {
	imageID = chi.URLParam(r, "*")
	if imageID == "" {
		imageID = chi.URLParam(r, "id")
	}
	if imageID == "" {
		return "", "", &paramError{"MISSING_ID", "Image ID is required"}
	}

	dirPrefix, finalSegment := "", imageID
	if before, after, ok := strings.CutLast(imageID, "/"); ok {
		// The directory part of the path is held to the same rules as ?d=:
		// "/images/../x/abc" must not reach storage as the key "../x/abc".
		if utils.ValidateDirectoryPath(utils.NormalizeDirectoryPath(before)) != nil || strings.Contains(before, "//") {
			return "", "", &paramError{"INVALID_ID", "Invalid image id"}
		}
		dirPrefix, finalSegment = before+"/", after
	}

	if base, possibleExt, ok := strings.CutLast(finalSegment, "."); ok {
		mapped, found := AllowedImageExtensions[strings.ToLower(possibleExt)]
		if !found {
			return "", "", &paramError{"INVALID_ID", "Invalid image id"}
		}
		extFormat = mapped
		finalSegment = base
		// Rebuilt by re-joining the prefix, never by trimming lengths off the
		// original string.
		imageID = dirPrefix + base
	}

	if !utils.IsValidImageID(finalSegment) {
		return "", "", &paramError{"INVALID_ID", "Invalid image id"}
	}
	return imageID, extFormat, nil
}

// authorizeDelivery enforces access control on the delivery and proxy routes.
//
// With HMAC_REQUIRED=true they are public-by-signature: the URL signature
// authorizes that exact path plus query, so no API key is needed — a browser
// cannot attach one to an <img> URL anyway.
//
// With HMAC_REQUIRED=false the route is open. There is no "API key instead"
// regime: validateSecurity refuses API_KEY_REQUIRED without HMAC_REQUIRED (and
// the converse), so the only deployment that reaches this branch is one with
// auth switched off altogether — a local or development setup.
//
// Returns false once it has already written the error response.
func (h *Handler) authorizeDelivery(w http.ResponseWriter, r *http.Request, query url.Values) (bool, *http.Request) {
	if h.config.Security.HMACRequired {
		return h.verifyDeliverySignature(w, r, query), r
	}
	return true, r
}

// verifyDeliverySignature checks the HMAC signature covering path and query.
//
// A missing or unparseable HMAC_REQUIRE_EXPIRY is a 500, not a default: the
// silent degradation would be accepting signed URLs that never expire.
func (h *Handler) verifyDeliverySignature(w http.ResponseWriter, r *http.Request, query url.Values) bool {
	signedPath := r.URL.Path
	if raw := r.URL.RawQuery; raw != "" {
		signedPath = r.URL.Path + "?" + raw
	}

	requireExpiry, err := hmacRequireExpiry()
	if err != nil {
		logger.Error().Err(err).Msg("HMAC_REQUIRE_EXPIRY misconfigured")
		h.sendError(w, http.StatusInternalServerError, "CONFIG_ERROR", "server HMAC expiry policy not configured")
		return false
	}

	if err := security.VerifyURLWithPolicy(
		query.Get("sig"),
		signedPath,
		h.config.Security.HMACKey,
		h.config.Security.HMACKeySalt,
		h.config.Security.HMACSignatureSize,
		true,
		requireExpiry,
	); err != nil {
		logger.Warn().Str("error", err.Error()).Msg("Invalid signature")
		h.sendError(w, http.StatusForbidden, "INVALID_SIGNATURE", "Invalid or missing URL signature")
		return false
	}
	return true
}

// fallbackFormat is the encoding used when neither the request nor the
// configuration names one.
const fallbackFormat = "webp"

// wantsTransformation reports whether the request asks for anything that
// changes the pixels.
//
// Format-only conversion is decided separately from the stored format.
func wantsTransformation(p *processor.ProcessingParams) bool {
	return p.Width != 0 || p.Height != 0 || p.Quality != 0 ||
		p.CropW != 0 || p.CropH != 0 ||
		p.Rotate != 0 || p.Flip != "" || p.WatermarkSource != "" ||
		p.Brightness != 0 || p.Contrast != 0 || p.Gamma != 0 ||
		p.Saturation != 0 || p.Hue != 0 || p.Blur != 0 || p.Sharpen != 0 ||
		p.Gravity != "" || p.TrimEnabled ||
		p.PaddingTop != 0 || p.PaddingRight != 0 || p.PaddingBottom != 0 || p.PaddingLeft != 0
}

// resolveOutputFormat settles the encoding to produce: what the caller asked
// for, else the configured default, else webp.
func (h *Handler) resolveOutputFormat(requested string) string {
	if requested != "" {
		return requested
	}
	if h.config.Processing.DefaultFormat != "" {
		return h.config.Processing.DefaultFormat
	}
	return fallbackFormat
}

// buildProcessedMetadata converts processor output into the storage metadata
// shape that serveImage expects, carrying over the caching directives that came
// from the query string.
//
// The epoch suppresses Last-Modified. The output digest supplies the ETag.
func (h *Handler) buildProcessedMetadata(imageID string, processed *processor.ProcessedImage, params *processor.ProcessingParams) *storage.ImageMetadata {
	meta := &storage.ImageMetadata{
		ID:           imageID,
		OriginalName: processed.Metadata.OriginalName,
		Format:       processed.Metadata.Format,
		Size:         processed.Metadata.Size,
		Width:        processed.Metadata.Width,
		Height:       processed.Metadata.Height,
		ContentType:  processed.Metadata.ContentType,
		CreatedAt:    time.Unix(0, 0),
		MaxAge:       params.MaxAge,
		SMaxAge:      params.SMaxAge,
	}
	if meta.ContentType == "" {
		meta.ContentType = h.imageProcessor.GetContentType(meta.Format)
	}
	return meta
}

// buildCachedMetadata describes a byte slice served straight from the LRU cache.
//
// As on a miss, there is no reliable wall-clock modification time.
func (h *Handler) buildCachedMetadata(imageID string, params *processor.ProcessingParams, size int) *storage.ImageMetadata {
	return &storage.ImageMetadata{
		ID:          imageID,
		ContentType: h.imageProcessor.GetContentType(params.Format),
		Format:      params.Format,
		Size:        int64(size),
		MaxAge:      params.MaxAge,
		SMaxAge:     params.SMaxAge,
		CreatedAt:   time.Unix(0, 0),
	}
}

// Reserve encoded input bytes before opening a stream. Only the flight
// leader needs a reservation. Close Jay before waiting on the native encoder.
func (h *Handler) fetchAndProcess(ctx context.Context, req deliveryRequest, key string) (*deliveryResult, error) {
	params := *req.params
	if key != "" {
		if data, ok := h.imageProcessor.GetFromCache(key); ok {
			return &deliveryResult{data: data, meta: h.buildCachedMetadata(req.imageID, &params, len(data))}, nil
		}
	}
	limit := req.original.Size
	if limit <= 0 {
		limit = h.maxSourceBytes()
	}
	budget := limit
	if params.WatermarkSource != "" {
		budget += maxWatermarkBytes
	}
	release, fe := h.admit(ctx, budget)
	if fe != nil {
		return nil, fe
	}
	defer release()
	retrieveCtx, cancel := context.WithTimeout(ctx, deliveryRetrieveTimeout)
	defer cancel()
	if wmErr := h.resolveWatermark(retrieveCtx, req.storageBackend, req.namespace, &params, req.overlayVersion); wmErr != nil {
		return nil, wmErr
	}
	reader, meta, fe := h.retrieveOriginal(retrieveCtx, req)
	if fe != nil {
		return nil, fe
	}
	if !sameRepresentation(req.original, meta) {
		_ = reader.Close()
		return nil, versionChanged
	}
	var input bytes.Buffer
	if meta.Size > 0 {
		input.Grow(int(meta.Size) + bytes.MinRead + 1)
	}
	n, err := input.ReadFrom(io.LimitReader(reader, limit+1))
	closeErr := reader.Close()
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || closeErr != nil {
		return nil, retrieveFailure(errors.Join(err, closeErr))
	}
	if n > h.maxSourceBytes() {
		return nil, sourceTooLarge()
	}
	if n > limit || (meta.Size > 0 && n != meta.Size) || (meta.ChecksumSHA256 != "" && hashutil.GenerateSHA256(input.Bytes()) != meta.ChecksumSHA256) {
		return nil, versionChanged
	}
	processCtx, stop := context.WithTimeout(ctx, deliveryProcessTimeout)
	defer stop()
	processed, err := h.imageProcessor.Process(processCtx, &input, &params, key)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		req.metrics.ImageProcessingTotal.WithLabelValues(meta.Format, params.Format, "error").Inc()
		return nil, processFailure(err)
	}
	req.metrics.ImageProcessingTotal.WithLabelValues(meta.Format, params.Format, "success").Inc()
	defer func() { _ = processed.Data.Close() }()
	data, err := processedBytes(processed)
	if err != nil {
		return nil, &fetchError{http.StatusInternalServerError, "PROCESSING_FAILED", "Failed to read processed image"}
	}
	return &deliveryResult{data: data, meta: h.buildProcessedMetadata(req.imageID, processed, &params)}, nil
}

func sameRepresentation(a, b *storage.ImageMetadata) bool {
	return a != nil && b != nil && representationTag(a) == representationTag(b) && a.Size == b.Size && a.ContentType == b.ContentType && a.Format == b.Format
}

// processedBytes returns the encoded output, reusing the processor's slice
// when it exposes one instead of copying it out of Data again.
func processedBytes(p *processor.ProcessedImage) ([]byte, error) {
	if p.Bytes != nil {
		return p.Bytes, nil
	}
	return io.ReadAll(p.Data)
}
