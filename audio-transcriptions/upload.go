package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxFileBytes   = 25 << 20
	maxPromptBytes = 16 << 10
)

func parseUpload(headers http.Header, body []byte) (upload, *apiError) {
	if len(body) > maxBodyBytes {
		return upload{}, &apiError{http.StatusRequestEntityTooLarge, "request_too_large", "multipart request exceeds 26 MiB", ""}
	}
	if hasEncoding(headers, "Content-Encoding", "identity") {
		return upload{}, &apiError{http.StatusUnsupportedMediaType, "unsupported_content_encoding", "request body must be uncompressed", ""}
	}
	rawType, single := uploadContentType(headers)
	if !single {
		return upload{}, invalidMultipart()
	}
	if rawType == "" {
		return upload{}, multipartRequired()
	}
	mediaType, params, err := mime.ParseMediaType(rawType)
	if err != nil {
		return upload{}, invalidMultipart()
	}
	if mediaType != "multipart/form-data" {
		return upload{}, multipartRequired()
	}
	boundary := params["boundary"]
	if !validUploadBoundary(boundary) {
		return upload{}, invalidMultipart()
	}

	result := upload{ResponseFormat: "json"}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	seen := make(map[string]struct{}, 6)
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return upload{}, invalidMultipart()
		}
		field := part.FormName()
		if field == "" {
			return upload{}, invalidMultipart()
		}
		limit := uploadFieldLimit(field)
		if limit == 0 {
			return upload{}, &apiError{http.StatusBadRequest, "unsupported_field", "unsupported multipart field", ""}
		}
		if _, duplicate := seen[field]; duplicate {
			return upload{}, &apiError{http.StatusBadRequest, "duplicate_field", "multipart field must occur only once", field}
		}
		seen[field] = struct{}{}
		partHeaders := http.Header(part.Header)
		if hasEncoding(partHeaders, "Content-Encoding", "identity") ||
			hasEncoding(partHeaders, "Content-Transfer-Encoding", "binary", "8bit", "7bit") {
			return upload{}, &apiError{http.StatusUnsupportedMediaType, "unsupported_content_encoding", "multipart parts must not be encoded", field}
		}
		filename := part.FileName()
		if field != "file" && filename != "" {
			return upload{}, invalidUploadField(field, "multipart field must be text")
		}
		data, err := io.ReadAll(io.LimitReader(part, int64(limit)+1))
		if err != nil {
			return upload{}, invalidMultipart()
		}
		if len(data) > limit {
			if field == "file" {
				return upload{}, &apiError{http.StatusRequestEntityTooLarge, "file_too_large", "audio file exceeds 25 MiB", "file"}
			}
			return upload{}, invalidUploadField(field, "multipart field is too large")
		}
		if field == "file" {
			if len(data) == 0 {
				return upload{}, &apiError{http.StatusBadRequest, "invalid_audio", "audio file is empty", "file"}
			}
			format := sniffUploadFormat(data)
			partType, single := uploadContentType(partHeaders)
			if format == "" || !single || !matchesAudioMetadata(format, filename, partType) {
				return upload{}, &apiError{http.StatusUnsupportedMediaType, "unsupported_audio_format", "file must be WAV or MP3 with matching metadata", "file"}
			}
			result.Data, result.Format = data, format
			continue
		}
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return upload{}, invalidUploadField(field, "multipart field must be valid UTF-8 text without NUL bytes")
		}
		if e := setUploadField(&result, field, string(data)); e != nil {
			return upload{}, e
		}
	}
	if result.Data == nil {
		return upload{}, &apiError{http.StatusBadRequest, "missing_file", "audio file is required", "file"}
	}
	return result, nil
}

func uploadFieldLimit(field string) int {
	switch field {
	case "file":
		return maxFileBytes
	case "prompt":
		return maxPromptBytes
	case "model":
		return 256
	case "language":
		return 64
	case "response_format", "temperature":
		return 32
	default:
		return 0
	}
}

func setUploadField(result *upload, field, value string) *apiError {
	if field != "prompt" {
		value = strings.TrimSpace(value)
	}
	switch field {
	case "model":
		result.Model = value
	case "language":
		result.Language = value
	case "prompt":
		result.Prompt = value
	case "response_format":
		switch value {
		case "json", "text", "verbose_json":
			result.ResponseFormat = value
		default:
			return invalidUploadField(field, "response_format must be json, text, or verbose_json")
		}
	case "temperature":
		temperature, err := strconv.ParseFloat(value, 64)
		if err != nil || !(temperature >= 0 && temperature <= 1) || strings.ContainsAny(value, "xX_") {
			return invalidUploadField(field, "temperature must be a number from 0 to 1")
		}
		result.Temperature = &temperature
	}
	return nil
}

func invalidMultipart() *apiError {
	return &apiError{http.StatusBadRequest, "invalid_multipart", "malformed multipart form", ""}
}

func multipartRequired() *apiError {
	return &apiError{http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be multipart/form-data", ""}
}

func invalidUploadField(field, message string) *apiError {
	return &apiError{http.StatusBadRequest, "invalid_field", message, field}
}

// A JSON-decoded http.Header need not use canonical keys. Inspect every value
// so casing or the order of repeated headers cannot hide conflicting metadata.
func uploadContentType(headers http.Header) (string, bool) {
	var value string
	found := false
	for name, values := range headers {
		if !strings.EqualFold(name, "Content-Type") || len(values) == 0 {
			continue
		}
		if found || len(values) != 1 {
			return "", false
		}
		value, found = strings.TrimSpace(values[0]), true
	}
	return value, true
}

func hasEncoding(headers http.Header, name string, allowed ...string) bool {
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			valid := false
			for _, encoding := range allowed {
				valid = valid || strings.EqualFold(value, encoding)
			}
			if !valid {
				return true
			}
		}
	}
	return false
}

func validUploadBoundary(boundary string) bool {
	if len(boundary) == 0 || len(boundary) > 70 || boundary[len(boundary)-1] == ' ' {
		return false
	}
	for i := range len(boundary) {
		b := boundary[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
			strings.ContainsRune("'()+_,-./:=? ", rune(b)) {
			continue
		}
		return false
	}
	return true
}

func matchesAudioMetadata(format, filename, contentType string) bool {
	filename = filename[strings.LastIndexAny(filename, `/\`)+1:]
	switch strings.ToLower(path.Ext(filename)) {
	case "", ".bin":
	case ".wav", ".wave":
		if format != "wav" {
			return false
		}
	case ".mp3":
		if format != "mp3" {
			return false
		}
	default:
		return false
	}
	if contentType == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch mediaType {
	case "application/octet-stream":
		return true
	case "audio/wav", "audio/wave", "audio/x-wav", "audio/vnd.wave":
		return format == "wav"
	case "audio/mpeg", "audio/mp3", "audio/x-mp3":
		return format == "mp3"
	default:
		return false
	}
}

// Sniff container/frame structure only; do not decode or validate codec data.
func sniffUploadFormat(data []byte) string {
	if len(data) >= 20 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		size := binary.LittleEndian.Uint32(data[4:8])
		// WAVs written to non-seekable streams may leave the length unknown.
		if size == 0xffffffff || (size >= 12 && uint64(size)+8 <= uint64(len(data))) {
			return "wav"
		}
	}
	if hasMP3Frame(data) {
		return "mp3"
	}
	return ""
}

func hasMP3Frame(data []byte) bool {
	if len(data) >= 3 && string(data[:3]) == "ID3" {
		if len(data) < 10 || data[3] < 2 || data[3] > 4 || data[4] == 0xff {
			return false
		}
		var size int
		for _, b := range data[6:10] {
			if b >= 128 {
				return false
			}
			size = size<<7 | int(b)
		}
		offset := 10 + size
		if data[3] == 4 && data[5]&0x10 != 0 {
			offset += 10 // The optional footer is outside the tag size.
		}
		if offset > len(data) {
			return false
		}
		data = data[offset:]
	}
	if len(data) < 5 || data[0] != 0xff || data[1]&0xe6 != 0xe2 {
		return false // MPEG sync and Layer III bits.
	}
	version, bitrateIndex, rateIndex := data[1]>>3&3, data[2]>>4, data[2]>>2&3
	if version == 1 || bitrateIndex == 15 || rateIndex == 3 || data[3]&3 == 2 {
		return false // Reserved header values.
	}
	if bitrateIndex == 0 {
		return true // Free-format frame length is not encoded in the header.
	}
	sampleRate := [...]int{44100, 48000, 32000}[rateIndex]
	coefficient := 144000
	bitrate := [...]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}[bitrateIndex]
	if version != 3 {
		coefficient = 72000
		bitrate = [...]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}[bitrateIndex]
		sampleRate /= 2
		if version == 0 {
			sampleRate /= 2
		}
	}
	frameSize := coefficient*bitrate/sampleRate + int(data[2]>>1&1)
	return len(data) >= frameSize
}
