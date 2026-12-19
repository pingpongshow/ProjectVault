package tray

import (
	"bytes"
	"encoding/binary"
)

// ICO wraps a square PNG in an .ico file, which the Windows tray wants. Windows
// Vista and later read PNG images inside .ico files.
func ICO(png []byte, size int) []byte {
	var b bytes.Buffer
	dim := byte(size)
	if size >= 256 {
		dim = 0
	}
	binary.Write(&b, binary.LittleEndian, []uint16{0, 1, 1}) // reserved, type icon, one image
	b.Write([]byte{dim, dim, 0, 0})                          // width, height, colours, reserved
	binary.Write(&b, binary.LittleEndian, []uint16{1, 32})   // planes, bits per pixel
	binary.Write(&b, binary.LittleEndian, []uint32{uint32(len(png)), 6 + 16})
	b.Write(png)
	return b.Bytes()
}
