package canvas

import "encoding/binary"

// boxes visits ISO BMFF boxes without trusting their declared sizes.
func boxes(data []byte, visit func(string, []byte) bool) bool {
	for len(data) > 0 {
		if len(data) < 8 {
			return false
		}
		size := uint64(binary.BigEndian.Uint32(data[:4]))
		header := uint64(8)
		switch size {
		case 0:
			size = uint64(len(data))
		case 1:
			if len(data) < 16 {
				return false
			}
			size = binary.BigEndian.Uint64(data[8:16])
			header = 16
		}
		if size < header || size > uint64(len(data)) {
			return false
		}
		if !visit(string(data[4:8]), data[header:size]) {
			return false
		}
		data = data[size:]
	}
	return true
}

// isVideoMP4 checks the container structure and requires a video track.
// It does not decode the video or establish that its contents are safe.
func isVideoMP4(data []byte) bool {
	var brand, movie, media, video bool
	ok := boxes(data, func(kind string, body []byte) bool {
		switch kind {
		case "ftyp":
			if len(body) < 8 || len(body)%4 != 0 {
				return false
			}
			for i := 0; i < len(body); i += 4 {
				if i == 4 {
					continue
				} // minor version
				switch string(body[i : i+4]) {
				case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8", "iso9", "mp41", "mp42", "avc1", "M4V ":
					brand = true
				}
			}
		case "mdat":
			media = len(body) > 0
		case "moov":
			movie = true
			return boxes(body, func(k string, b []byte) bool {
				if k != "trak" {
					return true
				}
				return boxes(b, func(k string, b []byte) bool {
					if k != "mdia" {
						return true
					}
					return boxes(b, func(k string, b []byte) bool {
						if k == "hdlr" && len(b) >= 12 && string(b[8:12]) == "vide" {
							video = true
						}
						return true
					})
				})
			})
		}
		return true
	})
	return ok && brand && movie && media && video
}
