package miplay

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"
)

// An empty mediaInfoEx notification opts in to track updates on HyperOS.
func mediaInfoAvailability() []byte {
	return []byte("\x0bmediaInfoEx\x16\x00\x00\x00\x0c\x06mTitle\x14\x00\x00\x00\x00")
}

func decodeMediaInfo(payload []byte) map[string]any {
	var info map[string]any
	// A phone can include a high-resolution cover in the same report as the track title.
	if len(payload) > 1024*1024 {
		return nil
	}
	if json.Unmarshal(bytes.TrimRight(payload, "\x00"), &info) == nil {
		return info
	}
	if len(payload) > 0 && payload[0] >= 1 && payload[0] <= 8 {
		lengthIndex := 5 + int(payload[0])
		if len(payload) > lengthIndex && int(payload[lengthIndex]) == len(payload)-lengthIndex-1 {
			if json.Unmarshal(payload[lengthIndex+1:], &info) == nil {
				return info
			}
		}
	}
	info = make(map[string]any)
	readMediaFields(payload, info, true)
	return info
}

// readMediaFields reads the bounded fields used by SET_MEDIA_INFO and NOTIFY.
func readMediaFields(data []byte, info map[string]any, allowContainer bool) {
	for len(data) > 1 {
		keyLength := int(data[0])
		if keyLength == 0 || len(data) < keyLength+2 {
			return
		}
		key := string(data[1 : 1+keyLength])
		fieldType := data[1+keyLength]
		data = data[2+keyLength:]
		var length uint32
		switch fieldType {
		case 0x04, 0x0c:
			if len(data) < 2 {
				return
			}
			length = uint32(binary.BigEndian.Uint16(data[:2]))
			data = data[2:]
		case 0x14, 0x16:
			if len(data) < 4 {
				return
			}
			length = binary.BigEndian.Uint32(data[:4])
			data = data[4:]
		case 0x03:
			length = 1
		case 0x07:
			length = 4
		case 0x09:
			length = 8
		default:
			return
		}
		if uint32(len(data)) < length {
			return
		}
		value := data[:length]
		data = data[length:]
		switch fieldType {
		case 0x04, 0x0c, 0x14:
			if utf8.Valid(value) {
				info[key] = string(value)
			}
		case 0x16:
			if allowContainer && key == "mediaInfoEx" {
				nested := make(map[string]any)
				readMediaFields(value, nested, false)
				info[key] = nested
			}
		}
	}
}

func (s *LegacyReceiverSession) captureMediaInfo(payload map[string]any) (map[string]string, string, []string) {
	sources := []map[string]any{payload}
	for _, key := range []string{"mediaInfo", "media_info", "mediaInfoEx", "metadata"} {
		switch nested := payload[key].(type) {
		case map[string]any:
			sources = append(sources, nested)
		case string:
			var decoded map[string]any
			if json.Unmarshal([]byte(nested), &decoded) == nil {
				sources = append(sources, decoded)
			}
		}
	}
	track := make(map[string]string)
	var fields []string
	var artworkShape string
	for _, source := range sources {
		for name := range source {
			if len(name) <= 32 && isASCII(name) && len(fields) < 24 {
				fields = append(fields, name)
			}
		}
		for field, aliases := range map[string][]string{
			"title": {"title", "mTitle", "songName"}, "artist": {"artist", "mArtist", "singer"},
			"album":   {"album", "mAlbum"},
			"artwork": {"artwork", "cover", "coverUrl", "mCoverUrl", "mArt", "artworkUrl", "albumArtURI", "mBitmap"},
		} {
			for _, alias := range aliases {
				if field == "artwork" {
					raw, present := source[alias]
					if !present || raw == nil {
						continue
					}
					var artwork string
					switch image := raw.(type) {
					case string:
						image = strings.TrimSpace(image)
						if image == "" {
							continue
						}
						artworkShape = fmt.Sprintf("%s string (%d bytes)", alias, len(image))
						artwork = validatedArtwork(image)
					case []any:
						artworkShape = fmt.Sprintf("%s byte array (%d entries)", alias, len(image))
						artwork = artworkFromByteArray(image)
					default:
						artworkShape = fmt.Sprintf("%s %T", alias, raw)
					}
					if artwork != "" {
						track[field] = artwork
						break
					}
					continue
				}
				value, _ := source[alias].(string)
				value = strings.TrimSpace(value)
				if value == "" {
					continue
				}
				for end := range value {
					if end >= 120 {
						value = value[:end]
						break
					}
				}
				track[field] = value
				break
			}
		}
	}
	if len(track) != 0 {
		s.mediaInfo = mergeTrack(s.mediaInfo, track)
	}
	sort.Strings(fields)
	return track, artworkShape, fields
}

func mergeTrack(previous, incoming map[string]string) map[string]string {
	merged := make(map[string]string, len(incoming))
	if incoming["title"] == "" || incoming["title"] == previous["title"] {
		for name, value := range previous {
			merged[name] = value
		}
	}
	for name, value := range incoming {
		merged[name] = value
	}
	return merged
}

func validatedArtwork(value string) string {
	encoded := value
	if strings.HasPrefix(value, "data:") {
		header, body, ok := strings.Cut(value, ",")
		if !ok || !strings.HasSuffix(header, ";base64") {
			return ""
		}
		encoded = body
	} else if len(value) <= 2048 {
		uri, err := url.Parse(value)
		if err == nil && uri.Host != "" && uri.User == nil && (uri.Scheme == "http" || uri.Scheme == "https") {
			return uri.String()
		}
	}
	if len(encoded) > 512*1024 {
		return ""
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return ""
	}
	return artworkDataURI(data)
}

func artworkFromByteArray(image []any) string {
	if len(image) > 384*1024 {
		return ""
	}
	decoded := make([]byte, len(image))
	for i, value := range image {
		number, ok := value.(float64)
		if !ok || number < -128 || number > 255 || number != float64(int(number)) {
			return ""
		}
		decoded[i] = byte(int(number))
	}
	return artworkDataURI(decoded)
}

func artworkDataURI(image []byte) string {
	mime := http.DetectContentType(image)
	switch mime {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(image)
	}
	return ""
}
