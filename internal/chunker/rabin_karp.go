package chunker

import (
	"encoding/base64"
)

// SplitPiecesRabinKarp splits data using LiveSync's v3-rabin-karp content-defined chunking algorithm.
// For text (isText=true), it returns UTF-8 string chunks; for binary (isText=false), Base64-encoded chunks.
func SplitPiecesRabinKarp(data []byte, isText bool, absoluteMaxPieceSize, minimumChunkSize int) []string {
	if len(data) == 0 {
		return nil
	}
	dataSize := len(data)
	plainSplit := isText

	chunkUnitPlain := 64
	const maxChunkCount = 500
	if plainSplit {
		if dataSize >= 4*1024*1024 {
			plainSplit = false
		} else {
			for {
				estimated := float64(dataSize) / float64(chunkUnitPlain*4)
				if estimated > maxChunkCount {
					chunkUnitPlain += 32
				} else {
					break
				}
			}
		}
	}

	const chunkUnitBinary = 256 * 1024
	fixedMaxChunkSize := chunkUnitBinary * 16
	if plainSplit {
		fixedMaxChunkSize = chunkUnitPlain * 16
	}

	const rkFloor = 30 * 1024
	effectiveMax := absoluteMaxPieceSize
	if effectiveMax < rkFloor {
		effectiveMax = rkFloor
	}
	maxChunkSize := fixedMaxChunkSize
	if effectiveMax < maxChunkSize {
		maxChunkSize = effectiveMax
	}

	proportionalGap := maxChunkSize / 4
	if proportionalGap < 1 {
		proportionalGap = 1
	}

	minBase := proportionalGap
	if plainSplit {
		minBase = chunkUnitPlain * 2
	}
	if minimumChunkSize > minBase {
		minBase = minimumChunkSize
	}
	minChunkSize := minBase
	if maxChunkSize < minChunkSize {
		minChunkSize = maxChunkSize
	}

	avgChunkSize := proportionalGap
	if plainSplit {
		avgChunkSize = chunkUnitPlain * 4
		if avgChunkSize < minChunkSize {
			avgChunkSize = minChunkSize
		}
		if avgChunkSize > maxChunkSize {
			avgChunkSize = maxChunkSize
		}
	}

	const windowSize = 48
	hashModulus := uint32(avgChunkSize)
	const boundaryPattern = uint32(1)
	const prime = int32(31)

	outgoingByteWeight := int32(1)
	for i := 0; i < windowSize-1; i++ {
		outgoingByteWeight *= prime
	}

	var hash int32
	chunkSize := 0
	chunkStart := 0
	var out []string

	isBoundary := func() bool {
		return chunkSize >= maxChunkSize || (chunkSize >= minChunkSize && uint32(hash)%hashModulus == boundaryPattern)
	}

	emit := func(b []byte) {
		if isText {
			out = append(out, string(b))
		} else {
			out = append(out, base64.StdEncoding.EncodeToString(b))
		}
	}

	for i := 0; i < len(data); i++ {
		b := data[i]
		if isBoundary() && (!isText || (b&192) != 128) {
			emit(data[chunkStart:i])
			chunkStart = i
			chunkSize = 0
		}
		var oldByte int32
		if i >= windowSize {
			oldByte = int32(data[i-windowSize])
		}
		hash = (hash-oldByte*outgoingByteWeight)*prime + int32(b)
		chunkSize++
	}
	emit(data[chunkStart:])
	return out
}

// Reassemble reconstructs raw file bytes from ordered chunks.
func Reassemble(chunks []string, isText bool) ([]byte, error) {
	if isText {
		total := 0
		for _, c := range chunks {
			total += len(c)
		}
		out := make([]byte, 0, total)
		for _, c := range chunks {
			out = append(out, c...)
		}
		return out, nil
	}
	var out []byte
	for _, c := range chunks {
		b, err := base64.StdEncoding.DecodeString(c)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}
