package check

import "bytes"

// huff is the all-zero-bits code of a JPEG Huffman table: its length and symbol.
type huff struct{ length, symbol int }

// checkJPEG walks the markers of a Motion JPEG frame, which may hold two fields.
func checkJPEG(b []byte) error {
	odd := func(s string) error { return oddErr{"JPEG " + s, 3} }
	if lead := len(b) - len(bytes.TrimLeft(b, "\x00")); lead >= minHole {
		return holeErr(lead)
	}
	if len(b) < 4 {
		return nil
	}
	if b[0] != 0xff || b[1] != 0xd8 {
		return odd("start marker is missing")
	}
	var dc, ac [4]huff
	var sof []byte
	for p := 0; p < len(b); {
		if b[p] != 0xff {
			return odd("segment does not end at a marker")
		}
		for p < len(b) && b[p] == 0xff {
			p++
		}
		if p == len(b) {
			return nil
		}
		m := b[p]
		p++
		switch {
		case m == 0xd8: // the standard tables apply when a frame carries none
			dc, ac, sof = [4]huff{{2, 0}, {2, 0}}, [4]huff{{2, 1}, {2, 0}}, nil
			continue
		case m == 0xd9:
			next := len(b) - len(bytes.TrimLeft(b[p:], "\x00\xff"))
			if next == len(b) || b[next] != 0xd8 || b[next-1] != 0xff {
				return nil // padding or private data after the image
			}
			p = next - 1
			continue
		case m == 1 || m >= 0xd0 && m <= 0xd7:
			continue
		case m < 0xc0:
			return odd("marker is invalid")
		}
		if len(b)-p < 2 {
			return nil // cut-off frames are common in camera files
		}
		n := int(be.Uint16(b[p:]))
		if n < 2 || n > len(b)-p {
			return odd("segment overruns the frame")
		}
		seg := b[p+2 : p+n]
		p += n
		switch m {
		case 0xc0, 0xc1:
			sof = seg
		case 0xc4:
			for len(seg) >= 17 {
				total, first := 0, 0
				for i, c := range seg[1:17] {
					if first == 0 && c > 0 {
						first = i + 1
					}
					total += int(c)
				}
				if total == 0 || total > len(seg)-17 {
					return odd("Huffman table is broken")
				}
				h := huff{first, int(seg[17])}
				if seg[0]>>4 == 0 {
					dc[seg[0]&3] = h
				} else {
					ac[seg[0]&3] = h
				}
				seg = seg[17+total:]
			}
		case 0xda:
			end := p
			for {
				i := bytes.IndexByte(b[end:], 0xff)
				if i < 0 || end+i+1 >= len(b) {
					end = len(b)
					break
				}
				end += i
				if c := b[end+1]; c == 0 || c >= 0xd0 && c <= 0xd7 {
					end += 2
				} else if c == 0xff {
					end++
				} else {
					break
				}
			}
			if limit := zeroLimit(sof, seg, dc, ac); limit > 0 {
				scan := b[p:end]
				if n := zeroRun(scan, limit, func(_, to int) bool { return to < len(scan) }); n > 0 {
					return holeErr(n)
				}
			}
			p = end
		}
	}
	return nil
}

// zeroLimit is the zero run length a baseline scan cannot reach, 0 when unknown.
func zeroLimit(sof, sos []byte, dc, ac [4]huff) int {
	if len(sof) < 6 || len(sos) < 1 || len(sof) < 6+3*int(sof[5]) || len(sos) < 1+2*int(sos[0]) {
		return 0
	}
	h, w, comps := int(be.Uint16(sof[1:])), int(be.Uint16(sof[3:])), sof[6:6+3*int(sof[5])]
	if h == 0 || w == 0 {
		return 0
	}
	bits, flat, mcuW, mcuH := 0, true, 8, 8
	if sos[0] > 1 {
		for c := 0; c < len(comps); c += 3 {
			mcuW, mcuH = max(mcuW, 8*int(comps[c+1]>>4)), max(mcuH, 8*int(comps[c+1]&15))
		}
	}
	for i := range int(sos[0]) {
		id, t := sos[1+i*2], sos[2+i*2]
		d, a := dc[t>>4&3], ac[t&3]
		if d.length == 0 || a.length == 0 {
			return 0
		}
		for c := 0; c < len(comps); c += 3 {
			if comps[c] == id {
				bits += int(comps[c+1]>>4) * int(comps[c+1]&15) * (d.length + d.symbol + a.length)
			}
		}
		flat = flat && a.symbol == 0
	}
	if !flat {
		return 1024 // zero bits here mean dozens of blocks with every coefficient set to -1
	}
	// Zero bits are flat blocks, so the run is bounded by the blocks in the image.
	return max(1024, (w/mcuW+1)*(h/mcuH+1)*bits/8+64)
}
