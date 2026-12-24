package main

import (
	"bytes"
	"encoding/binary"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"reflect"
	"strings"
	"testing"
)

type parserFixturePart struct {
	header textproto.MIMEHeader
	data   []byte
}

func parserFixtureFile(filename, mediaType string, data []byte) parserFixturePart {
	params := map[string]string{"name": "file"}
	if filename != "" {
		params["filename"] = filename
	}
	header := textproto.MIMEHeader{"Content-Disposition": {mime.FormatMediaType("form-data", params)}}
	if mediaType != "" {
		header.Set("Content-Type", mediaType)
	}
	return parserFixturePart{header, data}
}

func parserFixtureField(name, value string) parserFixturePart {
	return parserFixturePart{textproto.MIMEHeader{
		"Content-Disposition": {mime.FormatMediaType("form-data", map[string]string{"name": name})},
	}, []byte(value)}
}

func parserFixtureForm(t *testing.T, parts ...parserFixturePart) (http.Header, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.SetBoundary("upload-fixture+v1/example"); err != nil {
		t.Fatal(err)
	}
	for _, part := range parts {
		dst, err := writer.CreatePart(part.header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dst.Write(part.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return http.Header{"cOnTeNt-TyPe": {writer.FormDataContentType()}}, body.Bytes()
}

func parserFixtureWAVHeader(payloadBytes int) []byte {
	// Mono 16-bit PCM at 16 kHz.
	header := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	binary.LittleEndian.PutUint32(header[4:], uint32(36+payloadBytes))
	binary.LittleEndian.PutUint32(header[40:], uint32(payloadBytes))
	return header
}

func parserFixtureWAV() []byte {
	return append(parserFixtureWAVHeader(16), 0, 0, 1, 0, 2, 0, 3, 0, 255, 255, 254, 255, 253, 255, 0, 0)
}

func parserFixtureMP3() []byte {
	// Two silent MPEG-1 Layer III frames, 128 kbps at 44.1 kHz, no CRC.
	const frameSize = 417
	data := make([]byte, 2*frameSize)
	copy(data, "\xff\xfb\x90\x00")
	copy(data[frameSize:], "\xff\xfb\x90\x00")
	return data
}

func TestParseUploadFormatsAndOptions(t *testing.T) {
	wav, mp3 := parserFixtureWAV(), parserFixtureMP3()
	id3v23 := []byte("ID3\x03\x00\x00\x00\x00\x00\x12TIT2\x00\x00\x00\x08\x00\x00\x00Fixture")
	id3v24 := []byte("ID3\x04\x00\x10\x00\x00\x00\x12TIT2\x00\x00\x00\x08\x00\x00\x00Fixture3DI\x04\x00\x10\x00\x00\x00\x12")
	mpeg2 := make([]byte, 192) // MPEG-2 Layer III, 64 kbps at 24 kHz, mono.
	copy(mpeg2, "\xff\xf3\x84\xc0")
	streamWAV := append([]byte(nil), wav...)
	binary.LittleEndian.PutUint32(streamWAV[4:], 0xffffffff)
	binary.LittleEndian.PutUint32(streamWAV[40:], 0xffffffff)
	const prompt = "  Tiếng Việt: lợi suất, TCBS\n"
	zero, one, half := 0.0, 1.0, 0.5
	for _, tc := range []struct {
		name   string
		file   parserFixturePart
		fields []parserFixturePart
		want   upload
	}{
		{"WAV with all options", parserFixtureFile("clip.WAVE", "Audio/X-Wav; codec=pcm", wav), []parserFixturePart{
			parserFixtureField("model", "  whisper-1 "),
			parserFixtureField("language", " vi "),
			parserFixtureField("prompt", prompt),
			parserFixtureField("response_format", " verbose_json "),
			parserFixtureField("temperature", "5e-1"),
		}, upload{Format: "wav", Model: "whisper-1", Language: "vi", Prompt: prompt, ResponseFormat: "verbose_json", Temperature: &half}},
		{"WAV without filename or MIME", parserFixtureFile("", "", wav), nil, upload{Format: "wav", ResponseFormat: "json"}},
		{"WAV from non-seekable writer", parserFixtureFile("capture.bin", "application/octet-stream", streamWAV), nil, upload{Format: "wav", ResponseFormat: "json"}},
		{"MP3 MPEG frames without ID3", parserFixtureFile("capture.MP3", "application/octet-stream", mp3), []parserFixturePart{
			parserFixtureField("response_format", "text"), parserFixtureField("temperature", "0"),
		}, upload{Format: "mp3", ResponseFormat: "text", Temperature: &zero}},
		{"MP3 tagged without filename", parserFixtureFile("", "audio/mpeg", append(id3v23, mp3...)), []parserFixturePart{
			parserFixtureField("temperature", "1"),
		}, upload{Format: "mp3", ResponseFormat: "json", Temperature: &one}},
		{"MP3 with ID3 footer", parserFixtureFile("capture.mp3", "audio/mp3", append(id3v24, mp3...)), nil, upload{Format: "mp3", ResponseFormat: "json"}},
		{"MPEG-2 MP3 with extensionless filename", parserFixtureFile("capture", "", mpeg2), nil, upload{Format: "mp3", ResponseFormat: "json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers, body := parserFixtureForm(t, append(tc.fields, tc.file)...)
			headers["cOnTeNt-EnCoDiNg"] = []string{" IdEnTiTy "}
			got, err := parseUpload(headers, body)
			if err != nil {
				t.Fatalf("parseUpload: %+v", err)
			}
			if !bytes.Equal(got.Data, tc.file.data) {
				t.Fatal("parser changed file bytes")
			}
			got.Data = nil
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parsed options = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func assertUploadError(t *testing.T, got *apiError, status int, code, param string) {
	t.Helper()
	if got == nil || got.Status != status || got.Code != code || got.Param != param || got.Message == "" {
		t.Fatalf("error = %+v, want %d %s (param %q)", got, status, code, param)
	}
	if strings.Contains(got.Message, "secret-canary") || strings.Contains(got.Param, "secret-canary") {
		t.Fatal("validation reflected request data")
	}
}

func TestParseUploadMalformedRequest(t *testing.T) {
	validHeaders, body := parserFixtureForm(t, parserFixtureFile("recording.wav", "audio/wav", parserFixtureWAV()))
	const typeHeader = "cOnTeNt-TyPe"
	for _, tc := range []struct {
		name    string
		headers http.Header
		body    []byte
		status  int
		code    string
	}{
		{"missing Content-Type", nil, body, 415, "unsupported_media_type"},
		{"wrong Content-Type", http.Header{typeHeader: {"application/json"}}, body, 415, "unsupported_media_type"},
		{"malformed Content-Type", http.Header{typeHeader: {`multipart/form-data; boundary="secret-canary`}}, body, 400, "invalid_multipart"},
		{"missing boundary", http.Header{typeHeader: {"multipart/form-data"}}, body, 400, "invalid_multipart"},
		{"oversize boundary", http.Header{typeHeader: {"multipart/form-data; boundary=" + strings.Repeat("a", 71)}}, body, 400, "invalid_multipart"},
		{"conflicting Content-Type capitalization", http.Header{typeHeader: validHeaders[typeHeader], "Content-Type": {"application/json"}}, body, 400, "invalid_multipart"},
		{"compression", http.Header{typeHeader: validHeaders[typeHeader], "content-encoding": {"identity", "gzip"}}, body, 415, "unsupported_content_encoding"},
		{"empty body", validHeaders, nil, 400, "invalid_multipart"},
		{"truncated file part", validHeaders, body[:len(body)-80], 400, "invalid_multipart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseUpload(tc.headers, tc.body)
			assertUploadError(t, err, tc.status, tc.code, "")
		})
	}
}

func TestParseUploadInvalidParts(t *testing.T) {
	wav := parserFixtureWAV()
	goodFile := parserFixtureFile("clip.wav", "audio/wav", wav)
	partEncoded := parserFixtureFile("clip.wav", "audio/wav", wav)
	partEncoded.header.Set("Content-Transfer-Encoding", "quoted-printable")
	conflictingType := parserFixtureFile("clip.wav", "audio/wav", wav)
	conflictingType.header.Add("Content-Type", "audio/mpeg")
	fileNamedModel := parserFixtureField("model", "secret-canary")
	fileNamedModel.header.Set("Content-Disposition", `form-data; name="model"; filename="secret-canary"`)
	brokenSizeWAV := append([]byte(nil), wav...)
	binary.LittleEndian.PutUint32(brokenSizeWAV[4:], 1000)
	for _, tc := range []struct {
		name   string
		parts  []parserFixturePart
		status int
		code   string
		param  string
	}{
		{"missing file", nil, 400, "missing_file", "file"},
		{"empty file", []parserFixturePart{parserFixtureFile("clip.wav", "audio/wav", nil)}, 400, "invalid_audio", "file"},
		{"duplicate file", []parserFixturePart{goodFile, goodFile}, 400, "duplicate_field", "file"},
		{"duplicate field", []parserFixturePart{goodFile, parserFixtureField("model", "a"), parserFixtureField("model", "b")}, 400, "duplicate_field", "model"},
		{"unknown field", []parserFixturePart{goodFile, parserFixtureField("secret-canary", "secret-canary")}, 400, "unsupported_field", ""},
		{"missing disposition", []parserFixturePart{{data: []byte("secret-canary")}}, 400, "invalid_multipart", ""},
		{"encoded file", []parserFixturePart{partEncoded}, 415, "unsupported_content_encoding", "file"},
		{"file in text field", []parserFixturePart{goodFile, fileNamedModel}, 400, "invalid_field", "model"},
		{"text passed as audio", []parserFixturePart{parserFixtureFile("clip.wav", "audio/wav", []byte("secret-canary"))}, 415, "unsupported_audio_format", "file"},
		{"WAV size larger than part", []parserFixturePart{parserFixtureFile("clip.wav", "", brokenSizeWAV)}, 415, "unsupported_audio_format", "file"},
		{"RIFF but not WAVE", []parserFixturePart{parserFixtureFile("", "", []byte("RIFF\x0c\x00\x00\x00WEBPVP8L\x00\x00\x00\x00"))}, 415, "unsupported_audio_format", "file"},
		{"ID3 without audio frame", []parserFixturePart{parserFixtureFile("clip.mp3", "audio/mpeg", []byte("ID3\x03\x00\x00\x00\x00\x00\x00"))}, 415, "unsupported_audio_format", "file"},
		{"truncated MP3 frame", []parserFixturePart{parserFixtureFile("clip.mp3", "", parserFixtureMP3()[:20])}, 415, "unsupported_audio_format", "file"},
		{"MPEG sync not Layer III", []parserFixturePart{parserFixtureFile("clip.mp3", "", append([]byte{0xff, 0xfd}, parserFixtureMP3()[2:]...))}, 415, "unsupported_audio_format", "file"},
		{"ADTS AAC", []parserFixturePart{parserFixtureFile("", "", append([]byte{0xff, 0xf1}, parserFixtureMP3()[2:]...))}, 415, "unsupported_audio_format", "file"},
		{"filename contradicts magic", []parserFixturePart{parserFixtureFile("clip.mp3", "application/octet-stream", wav)}, 415, "unsupported_audio_format", "file"},
		{"MIME contradicts magic", []parserFixturePart{parserFixtureFile("clip.wav", "audio/mpeg", wav)}, 415, "unsupported_audio_format", "file"},
		{"conflicting part Content-Type", []parserFixturePart{conflictingType}, 415, "unsupported_audio_format", "file"},
		{"unsupported declared MIME", []parserFixturePart{parserFixtureFile("clip.wav", "text/plain", wav)}, 415, "unsupported_audio_format", "file"},
		{"unsupported extension", []parserFixturePart{parserFixtureFile("clip.m4a", "", wav)}, 415, "unsupported_audio_format", "file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers, body := parserFixtureForm(t, tc.parts...)
			_, err := parseUpload(headers, body)
			assertUploadError(t, err, tc.status, tc.code, tc.param)
		})
	}
}

func TestParseUploadInvalidFields(t *testing.T) {
	goodFile := parserFixtureFile("clip.wav", "audio/wav", parserFixtureWAV())
	for _, tc := range []struct {
		name, field, value string
	}{
		{"unsupported format", "response_format", "srt"},
		{"explicit blank format", "response_format", " "},
		{"malformed prompt", "prompt", "secret-canary\xff"},
		{"NUL in field", "model", "secret-canary\x00"},
		{"oversize model", "model", strings.Repeat("a", 257)},
		{"oversize language", "language", strings.Repeat("a", 65)},
		{"oversize prompt", "prompt", strings.Repeat("a", (16<<10)+1)},
		{"oversize response format", "response_format", strings.Repeat(" ", 28) + " text"},
		{"oversize temperature", "temperature", strings.Repeat("0", 33)},
		{"negative temperature", "temperature", "-0.01"},
		{"temperature greater than one", "temperature", "1.01"},
		{"temperature NaN", "temperature", "NaN"},
		{"temperature infinity", "temperature", "+Inf"},
		{"non-decimal temperature", "temperature", "0x1p-1"},
		{"explicit blank temperature", "temperature", " "},
		{"non-numeric temperature", "temperature", "secret-canary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers, body := parserFixtureForm(t, goodFile, parserFixtureField(tc.field, tc.value))
			_, err := parseUpload(headers, body)
			assertUploadError(t, err, 400, "invalid_field", tc.field)
		})
	}
}

func TestParseUploadSizeLimits(t *testing.T) {
	const fileLimit = 25 << 20
	const bodyLimit = 26 << 20
	body := bytes.NewBuffer(make([]byte, 0, bodyLimit+1))
	for _, size := range []int{fileLimit, fileLimit + 1} {
		body.Reset()
		writer := multipart.NewWriter(body)
		part, err := writer.CreateFormFile("file", "clip.wav")
		if err != nil {
			t.Fatal(err)
		}
		header := parserFixtureWAVHeader(size - 44)
		if _, err := part.Write(header); err != nil {
			t.Fatal(err)
		}
		var silence [32 << 10]byte
		for left := size - len(header); left > 0; left -= len(silence) {
			if _, err := part.Write(silence[:min(left, len(silence))]); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		got, parseErr := parseUpload(http.Header{"Content-Type": {writer.FormDataContentType()}}, body.Bytes())
		if size == fileLimit {
			if parseErr != nil || len(got.Data) != fileLimit || got.Format != "wav" {
				t.Fatalf("at file limit: got %d bytes, format %q, error %+v", len(got.Data), got.Format, parseErr)
			}
		} else {
			assertUploadError(t, parseErr, 413, "file_too_large", "file")
		}
	}
	_, err := parseUpload(nil, body.Bytes()[:bodyLimit+1])
	assertUploadError(t, err, 413, "request_too_large", "")
}
