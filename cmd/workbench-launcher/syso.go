package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	coffMachineAMD64 = 0x8664
	coffMachineARM64 = 0xAA64

	relAMD64Addr32NB = 0x0003
	relARM64Addr32NB = 0x0002

	rtIcon      = 3
	rtGroupIcon = 14
	langENUS    = 0x0409
)

type icoFrame struct {
	width       byte
	height      byte
	colorCount  byte
	reserved    byte
	planes      uint16
	bitCount    uint16
	bytesInRes  uint32
	imageOffset uint32
	data        []byte
}

func parseICO(ico []byte) ([]icoFrame, error) {
	if len(ico) < 6 {
		return nil, errors.New("ico too short for header")
	}
	reserved := binary.LittleEndian.Uint16(ico[0:2])
	typ := binary.LittleEndian.Uint16(ico[2:4])
	count := int(binary.LittleEndian.Uint16(ico[4:6]))
	if reserved != 0 || typ != 1 || count == 0 {
		return nil, fmt.Errorf("invalid ico header: reserved=%d type=%d count=%d", reserved, typ, count)
	}
	if len(ico) < 6+count*16 {
		return nil, errors.New("ico too short for directory entries")
	}
	frames := make([]icoFrame, count)
	for i := 0; i < count; i++ {
		base := 6 + i*16
		f := icoFrame{
			width:       ico[base],
			height:      ico[base+1],
			colorCount:  ico[base+2],
			reserved:    ico[base+3],
			planes:      binary.LittleEndian.Uint16(ico[base+4 : base+6]),
			bitCount:    binary.LittleEndian.Uint16(ico[base+6 : base+8]),
			bytesInRes:  binary.LittleEndian.Uint32(ico[base+8 : base+12]),
			imageOffset: binary.LittleEndian.Uint32(ico[base+12 : base+16]),
		}
		end := uint64(f.imageOffset) + uint64(f.bytesInRes)
		if end > uint64(len(ico)) || f.bytesInRes == 0 {
			return nil, fmt.Errorf("ico frame %d out of bounds", i)
		}
		f.data = ico[f.imageOffset:end]
		frames[i] = f
	}
	return frames, nil
}

// buildIconSYSO packs a Windows .ico file into a deterministic COFF .syso
// object containing RT_ICON (3) and RT_GROUP_ICON (14) resources so Go links
// the Hirdforge brand icon directly into Hirdforge Workbench.exe.
func buildIconSYSO(ico []byte, machine, relocType uint16) ([]byte, error) {
	frames, err := parseICO(ico)
	if err != nil {
		return nil, err
	}
	n := len(frames)

	// Build GRPICONDIR payload (6-byte header + 14 bytes per icon entry).
	var grp bytes.Buffer
	_ = binary.Write(&grp, binary.LittleEndian, uint16(0)) // reserved
	_ = binary.Write(&grp, binary.LittleEndian, uint16(1)) // type = ICO
	_ = binary.Write(&grp, binary.LittleEndian, uint16(n)) // count
	for i, f := range frames {
		grp.WriteByte(f.width)
		grp.WriteByte(f.height)
		grp.WriteByte(f.colorCount)
		grp.WriteByte(f.reserved)
		_ = binary.Write(&grp, binary.LittleEndian, f.planes)
		_ = binary.Write(&grp, binary.LittleEndian, f.bitCount)
		_ = binary.Write(&grp, binary.LittleEndian, f.bytesInRes)
		_ = binary.Write(&grp, binary.LittleEndian, uint16(i+1)) // RT_ICON id
	}
	grpBytes := grp.Bytes()

	// Layout of .rsrc section:
	//   [0] Root dir (16 + 2*8 = 32 bytes): RT_ICON (3), RT_GROUP_ICON (14)
	//   [1] RT_ICON name/id dir (16 + n*8 bytes): IDs 1..n
	//   [2] RT_GROUP_ICON name/id dir (16 + 1*8 = 24 bytes): ID 1
	//   [3] n language dirs for RT_ICON (each 16 + 1*8 = 24 bytes)
	//   [4] 1 language dir for RT_GROUP_ICON (24 bytes)
	//   [5] (n+1) IMAGE_RESOURCE_DATA_ENTRY structs (each 16 bytes)
	//   [6] (n+1) raw payloads, each 4-byte aligned
	rootDirOff := uint32(0)
	iconDirOff := rootDirOff + 16 + 2*8
	groupDirOff := iconDirOff + 16 + uint32(n)*8
	iconLangBase := groupDirOff + 16 + 8
	groupLangOff := iconLangBase + uint32(n)*24
	dataEntryBase := groupLangOff + 24
	payloadBase := dataEntryBase + uint32(n+1)*16

	payloadOffsets := make([]uint32, n+1)
	payloadSizes := make([]uint32, n+1)
	cur := payloadBase
	for i, f := range frames {
		payloadOffsets[i] = cur
		payloadSizes[i] = uint32(len(f.data))
		cur = align4(cur + uint32(len(f.data)))
	}
	payloadOffsets[n] = cur
	payloadSizes[n] = uint32(len(grpBytes))
	rsrcSize := align4(cur + uint32(len(grpBytes)))

	rsrc := make([]byte, rsrcSize)
	writeDir := func(off uint32, entries [][2]uint32) {
		binary.LittleEndian.PutUint16(rsrc[off+14:off+16], uint16(len(entries)))
		for i, e := range entries {
			eOff := off + 16 + uint32(i)*8
			binary.LittleEndian.PutUint32(rsrc[eOff:eOff+4], e[0])
			binary.LittleEndian.PutUint32(rsrc[eOff+4:eOff+8], e[1])
		}
	}

	const subDirBit = uint32(0x80000000)

	// Root directory: RT_ICON (3) and RT_GROUP_ICON (14).
	writeDir(rootDirOff, [][2]uint32{
		{rtIcon, subDirBit | iconDirOff},
		{rtGroupIcon, subDirBit | groupDirOff},
	})

	// RT_ICON IDs 1..n.
	iconEntries := make([][2]uint32, n)
	for i := 0; i < n; i++ {
		iconEntries[i] = [2]uint32{uint32(i + 1), subDirBit | (iconLangBase + uint32(i)*24)}
	}
	writeDir(iconDirOff, iconEntries)

	// RT_GROUP_ICON ID 1.
	writeDir(groupDirOff, [][2]uint32{
		{1, subDirBit | groupLangOff},
	})

	// Language directories -> IMAGE_RESOURCE_DATA_ENTRY.
	for i := 0; i < n; i++ {
		writeDir(iconLangBase+uint32(i)*24, [][2]uint32{
			{langENUS, dataEntryBase + uint32(i)*16},
		})
	}
	writeDir(groupLangOff, [][2]uint32{
		{langENUS, dataEntryBase + uint32(n)*16},
	})

	// IMAGE_RESOURCE_DATA_ENTRY + relocation offsets.
	relocOffsets := make([]uint32, n+1)
	for i := 0; i <= n; i++ {
		dOff := dataEntryBase + uint32(i)*16
		binary.LittleEndian.PutUint32(rsrc[dOff:dOff+4], payloadOffsets[i])
		binary.LittleEndian.PutUint32(rsrc[dOff+4:dOff+8], payloadSizes[i])
		relocOffsets[i] = dOff
	}

	// Payloads.
	for i, f := range frames {
		copy(rsrc[payloadOffsets[i]:], f.data)
	}
	copy(rsrc[payloadOffsets[n]:], grpBytes)

	// Assemble COFF object:
	//   20-byte file header + 40-byte section header + rsrc + relocs + 1 symbol (18B) + 4B string table.
	const (
		fileHdrSize = 20
		secHdrSize  = 40
		rsrcRawPtr  = fileHdrSize + secHdrSize
	)
	relocPtr := uint32(rsrcRawPtr) + rsrcSize
	symTablePtr := relocPtr + uint32(len(relocOffsets))*10

	var out bytes.Buffer
	// COFF File Header.
	_ = binary.Write(&out, binary.LittleEndian, machine)
	_ = binary.Write(&out, binary.LittleEndian, uint16(1)) // NumberOfSections
	_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // TimeDateStamp
	_ = binary.Write(&out, binary.LittleEndian, symTablePtr)
	_ = binary.Write(&out, binary.LittleEndian, uint32(1)) // NumberOfSymbols
	_ = binary.Write(&out, binary.LittleEndian, uint16(0)) // SizeOfOptionalHeader
	_ = binary.Write(&out, binary.LittleEndian, uint16(0)) // Characteristics

	// COFF Section Header (.rsrc).
	secName := [8]byte{'.', 'r', 's', 'r', 'c', 0, 0, 0}
	out.Write(secName[:])
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))                 // VirtualSize
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))                 // VirtualAddress
	_ = binary.Write(&out, binary.LittleEndian, rsrcSize)                  // SizeOfRawData
	_ = binary.Write(&out, binary.LittleEndian, uint32(rsrcRawPtr))        // PointerToRawData
	_ = binary.Write(&out, binary.LittleEndian, relocPtr)                  // PointerToRelocations
	_ = binary.Write(&out, binary.LittleEndian, uint32(0))                 // PointerToLinenumbers
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(relocOffsets))) // NumberOfRelocations
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))                 // NumberOfLinenumbers
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x40000040))        // CNT_INITIALIZED_DATA | MEM_READ

	// .rsrc data.
	out.Write(rsrc)

	// Relocations (pointing OffsetToData in each DATA_ENTRY at symbol 0 ".rsrc").
	for _, off := range relocOffsets {
		_ = binary.Write(&out, binary.LittleEndian, off)       // VirtualAddress
		_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // SymbolTableIndex (.rsrc)
		_ = binary.Write(&out, binary.LittleEndian, relocType) // Type
	}

	// Symbol table (1 static symbol for section 1 ".rsrc").
	out.Write(secName[:])
	_ = binary.Write(&out, binary.LittleEndian, uint32(0)) // Value
	_ = binary.Write(&out, binary.LittleEndian, int16(1))  // SectionNumber (1-based)
	_ = binary.Write(&out, binary.LittleEndian, uint16(0)) // Type
	out.WriteByte(3)                                       // StorageClass = IMAGE_SYM_CLASS_STATIC
	out.WriteByte(0)                                       // NumberOfAuxSymbols

	// Empty string table (size = 4).
	_ = binary.Write(&out, binary.LittleEndian, uint32(4))

	return out.Bytes(), nil
}

func align4(v uint32) uint32 {
	return (v + 3) &^ 3
}
