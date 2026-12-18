// A tiny, dependency-free QR encoder (Wave A4 — phone pairing QR).
//
// Byte mode, EC level M, versions 1..10 — enough for pairing URLs of a few
// hundred characters. The output is a plain module matrix the caller renders
// as structured React <svg> rects (never dangerouslySetInnerHTML, never a
// data: URL) so the QR inherits the theme like every other icon in the house.
//
// Reference: ISO/IEC 18004 byte-segment path with RS block interleaving
// (the classic Nayuki reference structure), trimmed to what we need.

// Total codewords (data + EC) per version, level M (standard table, v1..10).
const TOTAL_CODEWORDS_M = [0, 26, 44, 70, 100, 134, 172, 196, 242, 292, 346];
// EC blocks for level M: entries are [count, dataCodewordsPerBlock] pairs;
// the EC codewords per block follow from total - data.
const ECC_BLOCKS_M: Record<number, Array<[number, number]>> = {
  1: [[1, 16]],
  2: [[1, 28]],
  3: [[1, 44]],
  4: [[2, 32]],
  5: [[2, 43]],
  6: [[4, 27]],
  7: [[4, 31]],
  8: [[2, 38], [2, 39]],
  9: [[3, 36], [2, 37]],
  10: [[4, 43], [1, 44]],
};

const ALIGN_POS: Record<number, number[]> = {
  1: [],
  2: [6, 18],
  3: [6, 22],
  4: [6, 26],
  5: [6, 30],
  6: [6, 34],
  7: [6, 22, 38],
  8: [6, 24, 42],
  9: [6, 26, 46],
  10: [6, 28, 50],
};

// GF(256) with the QR primitive polynomial 0x11D.
const GF_EXP = new Uint8Array(512);
const GF_LOG = new Uint8Array(256);
(() => {
  let x = 1;
  for (let i = 0; i < 255; i++) {
    GF_EXP[i] = x;
    GF_LOG[x] = i;
    x <<= 1;
    if (x & 0x100) x ^= 0x11d;
  }
  for (let i = 255; i < 512; i++) GF_EXP[i] = GF_EXP[i - 255];
})();

function gfMul(a: number, b: number): number {
  if (a === 0 || b === 0) return 0;
  return GF_EXP[GF_LOG[a] + GF_LOG[b]];
}

function rsGenerator(degree: number): Uint8Array {
  let poly = new Uint8Array([1]);
  for (let i = 0; i < degree; i++) {
    const next = new Uint8Array(poly.length + 1);
    for (let j = 0; j < poly.length; j++) {
      next[j] ^= poly[j];
      next[j + 1] ^= gfMul(poly[j], GF_EXP[i]);
    }
    poly = next;
  }
  return poly;
}

function rsRemainder(data: Uint8Array, gen: Uint8Array): Uint8Array {
  const degree = gen.length - 1;
  const res = new Uint8Array(degree);
  for (const byte of data) {
    const factor = byte ^ res[0];
    res.copyWithin(0, 1);
    res[degree - 1] = 0;
    for (let i = 0; i < degree; i++) {
      res[i] ^= gfMul(gen[i + 1], factor);
    }
  }
  return res;
}

export interface QrMatrix {
  size: number;
  // modules[row][col] === true is a dark module.
  modules: boolean[][];
}

/**
 * Encode `text` (UTF-8) as a QR code. Returns null when the payload is too
 * large for versions 1..10 at EC level M; the caller renders a friendly
 * fallback instead of throwing.
 */
export function encodeQr(text: string): QrMatrix | null {
  const bytes = new TextEncoder().encode(text);
  let version = 0;
  let dataCodewords = 0;
  let ecPerBlock = 0;
  for (let v = 1; v <= 10; v++) {
    const blocks = ECC_BLOCKS_M[v];
    let dataCap = 0;
    let blockCount = 0;
    for (const [count, per] of blocks) {
      dataCap += count * per;
      blockCount += count;
    }
    const ecTotal = TOTAL_CODEWORDS_M[v] - dataCap;
    if (ecTotal !== blockCount * ecCodewordsFor(v)) continue; // table drift guard
    ecPerBlock = ecTotal / blockCount;
    const countBits = v <= 9 ? 8 : 16;
    const needBits = 4 + countBits + bytes.length * 8;
    if (dataCap * 8 >= needBits) {
      version = v;
      dataCodewords = dataCap;
      break;
    }
  }
  if (version === 0) return null;

  // --- bit stream: mode 0100 (byte), count, payload, terminator, pad -------
  const bits: number[] = [];
  const push = (value: number, len: number): void => {
    for (let i = len - 1; i >= 0; i--) bits.push((value >>> i) & 1);
  };
  push(0b0100, 4);
  push(bytes.length, version <= 9 ? 8 : 16);
  for (const b of bytes) push(b, 8);
  const capacityBits = dataCodewords * 8;
  push(0, Math.min(4, capacityBits - bits.length));
  push(0, (8 - (bits.length % 8)) % 8);
  const padBytes = [0xec, 0x11];
  let padIdx = 0;
  while (bits.length < capacityBits) {
    push(padBytes[padIdx % 2], 8);
    padIdx++;
  }
  const data = new Uint8Array(dataCodewords);
  for (let i = 0; i < bits.length; i++) {
    data[i >>> 3] |= bits[i] << (7 - (i & 7));
  }

  // --- split into RS blocks, compute EC, interleave -------------------------
  const gen = rsGenerator(ecPerBlock);
  const dataBlocks: Uint8Array[] = [];
  const ecBlocks: Uint8Array[] = [];
  let offset = 0;
  for (const [count, per] of ECC_BLOCKS_M[version]) {
    for (let b = 0; b < count; b++) {
      const block = data.slice(offset, offset + per);
      offset += per;
      dataBlocks.push(block);
      ecBlocks.push(rsRemainder(block, gen));
    }
  }
  const interwoven: number[] = [];
  const maxData = Math.max(...dataBlocks.map((b) => b.length));
  for (let i = 0; i < maxData; i++) {
    for (const block of dataBlocks) {
      if (i < block.length) interwoven.push(block[i]);
    }
  }
  const maxEc = Math.max(...ecBlocks.map((b) => b.length));
  for (let i = 0; i < maxEc; i++) {
    for (const block of ecBlocks) {
      if (i < block.length) interwoven.push(block[i]);
    }
  }

  // --- place function modules ------------------------------------------------
  const size = version * 4 + 17;
  const modules: boolean[][] = Array.from({ length: size }, () =>
    Array<boolean>(size).fill(false),
  );
  const reserved: boolean[][] = Array.from({ length: size }, () =>
    Array<boolean>(size).fill(false),
  );
  const setFn = (r: number, c: number, dark: boolean): void => {
    modules[r][c] = dark;
    reserved[r][c] = true;
  };

  const finder = (row: number, col: number): void => {
    for (let dr = -1; dr <= 7; dr++) {
      for (let dc = -1; dc <= 7; dc++) {
        const r = row + dr;
        const c = col + dc;
        if (r < 0 || r >= size || c < 0 || c >= size) continue;
        const inRing =
          dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6 &&
          (dr === 0 || dr === 6 || dc === 0 || dc === 6 ||
            (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4));
        setFn(r, c, inRing);
      }
    }
  };
  finder(0, 0);
  finder(0, size - 7);
  finder(size - 7, 0);
  for (let i = 8; i < size - 8; i++) {
    setFn(6, i, i % 2 === 0);
    setFn(i, 6, i % 2 === 0);
  }
  const aligns = ALIGN_POS[version];
  for (const r of aligns) {
    for (const c of aligns) {
      // Skip ONLY the centers that overlap the three finder patterns — never
      // the `reserved` check. The row-6/col-6 timing loop above marks
      // (6, 22) and (22, 6) as reserved on versions 7-10, and skipping those
      // alignment patterns would corrupt 40 data bits (matches
      // pkg/netaccess/qr.go: the alignment pattern legitimately reuses the
      // timing modules; its dark/light ring is parity-identical there).
      const overlap =
        (r <= 8 && c <= 8) ||
        (r <= 8 && c >= size - 8) ||
        (r >= size - 8 && c <= 8);
      if (overlap) continue;
      for (let dr = -2; dr <= 2; dr++) {
        for (let dc = -2; dc <= 2; dc++) {
          setFn(r + dr, c + dc, Math.max(Math.abs(dr), Math.abs(dc)) !== 1);
        }
      }
    }
  }
  // Format info areas (values written once the mask is chosen).
  for (let i = 0; i <= 8; i++) {
    if (i !== 6) {
      reserved[8][i] = true;
      reserved[i][8] = true;
    }
  }
  reserved[8][8] = true;
  for (let i = 0; i < 8; i++) {
    reserved[size - 1 - i][8] = true;
    reserved[8][size - 1 - i] = true;
  }
  modules[size - 8][8] = true; // always-dark module (not a data cell)

  // Version information blocks (versions >= 7): 18 bits per copy, per
  // ISO/IEC 18004 — the 3x6 block sits beside the top-right finder and the
  // 6x3 block beside the bottom-left finder, so finder patterns are never
  // overwritten. Reserved here; the actual bits are (re)written per mask
  // candidate by writeVersionInfo inside applyFormat.
  let verBits = 0;
  if (version >= 7) {
    let rem = version;
    for (let i = 0; i < 12; i++) {
      rem = ((rem << 1) ^ (((rem >>> 11) & 1) * 0x1f25)) & 0xfff;
    }
    verBits = (version << 12) | rem;
    for (let i = 0; i < 18; i++) {
      reserved[Math.floor(i / 3)][size - 11 + (i % 3)] = true;
      reserved[size - 11 + (i % 3)][Math.floor(i / 3)] = true;
    }
    for (let i = 0; i < 18; i++) {
      const v = ((verBits >>> i) & 1) === 1;
      modules[Math.floor(i / 3)][size - 11 + (i % 3)] = v;
      modules[size - 11 + (i % 3)][Math.floor(i / 3)] = v;
    }
  }

  // Data placement: zig-zag from the bottom-right, skipping column 6.
  let bitIdx = 0;
  for (let right = size - 1; right >= 1; right -= 2) {
    if (right === 6) right = 5;
    for (let vert = 0; vert < size; vert++) {
      for (let j = 0; j < 2; j++) {
        const col = right - j;
        const upward = ((right + 1) & 2) === 0;
        const row = upward ? size - 1 - vert : vert;
        if (reserved[row][col]) continue;
        let dark = false;
        if (bitIdx < interwoven.length * 8) {
          const byte = interwoven[bitIdx >>> 3];
          dark = ((byte >>> (7 - (bitIdx & 7))) & 1) === 1;
        }
        modules[row][col] = dark;
        bitIdx++;
      }
    }
  }

  // --- masks: pick the lowest-penalty one ------------------------------------
  let bestPenalty = Number.POSITIVE_INFINITY;
  let bestGrid: boolean[][] = modules;
  for (let mask = 0; mask < 8; mask++) {
    const grid = modules.map((rowArr, r) =>
      rowArr.map((v, c) => (reserved[r][c] ? v : v !== maskApplied(mask, r, c))),
    );
    applyFormat(grid, mask, size);
    const penalty = formatPenalty(grid);
    if (penalty < bestPenalty) {
      bestPenalty = penalty;
      bestGrid = grid;
    }
  }
  return { size, modules: bestGrid };
}

function ecCodewordsFor(version: number): number {
  // EC codewords per block for level M (standard table, versions 1..10).
  const EC = [0, 10, 16, 26, 18, 24, 16, 18, 22, 22, 26];
  return EC[version] ?? 0;
}

function maskApplied(mask: number, row: number, col: number): boolean {
  switch (mask) {
    case 0: return (row + col) % 2 === 0;
    case 1: return row % 2 === 0;
    case 2: return col % 3 === 0;
    case 3: return (row + col) % 3 === 0;
    case 4: return (Math.floor(row / 2) + Math.floor(col / 3)) % 2 === 0;
    case 5: return ((row * col) % 2) + ((row * col) % 3) === 0;
    case 6: return (((row * col) % 2) + ((row * col) % 3)) % 2 === 0;
    default: return (((row + col) % 2) + ((row * col) % 3)) % 2 === 0;
  }
}

// Format-info BCH(15,5) codewords for EC level M, one per mask 0..7
// (data = 0b00 << 3 | mask, masked with 0b101010000010010).
const FORMAT_BITS_M = [
  0x5412, 0x5125, 0x5E7C, 0x5B4B, 0x45F9, 0x40CE, 0x4F97, 0x4AA0,
];

function applyFormat(grid: boolean[][], mask: number, size: number): void {
  const fmt = FORMAT_BITS_M[mask] ?? FORMAT_BITS_M[0];
  // ISO/IEC 18004 Figure 25 bit order: the MSB (bit 14 of the value) is
  // written first at (8,0) and (size-1,8). b counts Figure-25 positions
  // 0..14, so value bit = fmt >> (14 - b).
  const bit = (b: number): boolean => ((fmt >>> (14 - b)) & 1) === 1;
  // Copy 1 around the top-left finder: MSB first at (8,0), then row 8
  // (skipping the (8,6) timing module) and col 8 downward.
  grid[8][0] = bit(0);
  grid[8][1] = bit(1);
  grid[8][2] = bit(2);
  grid[8][3] = bit(3);
  grid[8][4] = bit(4);
  grid[8][5] = bit(5);
  grid[8][7] = bit(6);
  grid[8][8] = bit(7);
  grid[7][8] = bit(8);
  for (let i = 0; i < 6; i++) grid[5 - i][8] = bit(9 + i);
  // Copy 2 (ISO/IEC 18004 Fig. 25): bottom-left col takes MSB bit(0)..bit(6)
  // bottom-up from (size-1,8); top-right row takes bit(7)..bit(14) left-to-right.
  for (let b = 0; b < 7; b++) grid[size - 1 - b][8] = bit(b);
  for (let b = 0; b < 8; b++) grid[8][size - 8 + b] = bit(7 + b);
  // Version information (versions >= 7) — reserved cells, identical in both
  // copies of the format pass, matching pkg/netaccess/qr.go placement.
  if (size >= 45) {
    const version = Math.floor((size - 17) / 4);
    let rem = version;
    for (let i = 0; i < 12; i++) {
      rem = ((rem << 1) ^ (((rem >>> 11) & 1) * 0x1f25)) & 0xfff;
    }
    const verBits = (version << 12) | rem;
    for (let i = 0; i < 18; i++) {
      const v = ((verBits >>> i) & 1) === 1;
      grid[Math.floor(i / 3)][size - 11 + (i % 3)] = v;
      grid[size - 11 + (i % 3)][Math.floor(i / 3)] = v;
    }
  }
  grid[size - 8][8] = true; // dark module
}

function formatPenalty(grid: boolean[][]): number {
  const size = grid.length;
  let penalty = 0;
  // Rule 1: runs of 5+ same-color modules in rows and columns.
  const scan = (line: boolean[]): void => {
    let run = 1;
    for (let i = 1; i < line.length; i++) {
      if (line[i] === line[i - 1]) {
        run++;
      } else {
        if (run >= 5) penalty += run - 2;
        run = 1;
      }
    }
    if (run >= 5) penalty += run - 2;
  };
  for (let r = 0; r < size; r++) scan(grid[r]);
  for (let c = 0; c < size; c++) scan(grid.map((row) => row[c]));
  // Rule 2: 2x2 blocks of one color.
  for (let r = 0; r < size - 1; r++) {
    for (let c = 0; c < size - 1; c++) {
      const v = grid[r][c];
      if (v === grid[r][c + 1] && v === grid[r + 1][c] && v === grid[r + 1][c + 1]) {
        penalty += 3;
      }
    }
  }
  return penalty;
}