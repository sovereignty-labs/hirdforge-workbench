// The tomte: the Hirdforge house character, drawn as one SVG string.
//
// The drawing is the approved card's generator, carried over unchanged apart
// from types and the text on the evidence chip. The body palette below is
// fixed and never carries state. Only the lantern and the face change, and
// those come from the mood, which comes from the thread's recorded state
// (tomteMood.ts) — never from anything a model says. A turn that failed
// cannot be drawn as fine.
//
// This file is the only place the body palette may appear.
//
// Motion hooks: elements that the dedicated animation sheet (tomteAnimation.css,
// imported from Tomte.tsx) animates carry `tm-*` classes. The sheet is pure
// CSS and never changes colors or geometry here.

export type TomteMood = "asleep" | "working" | "done" | "needs" | "unwell";

function escapeXml(s: string): string {
  return s.replace(/[<>&"']/g, (c) => `&#${c.charCodeAt(0)};`);
}

const P={cap:'#1F4D44',capS:'#173C35',capH:'#2C6A5D',skin:'#D9BBA8',nose:'#C98F78',beard:'#E6F1EE',beardS:'#BFD0CB',must:'#F4F9F7',coat:'#2B3F3E',mit:'#3A5552',boot:'#22302F',eye:'#0E1417',t3:'#5E726D',t2:'#98ADA8',frame:'#5E726D',metal:'#3A4E4C'};
const ST: Record<TomteMood, {lamp: string; glow: number; glass: number; eyes: string; droop: number; left: string; x: string}> = {
 asleep:{lamp:'#31E0A3',glow:.10,glass:.22,eyes:'closed',droop:1,left:'rest',x:'zz'},
 working:{lamp:'#31E0A3',glow:.5,glass:.9,eyes:'look',droop:0,left:'rest',x:'sparks'},
 done:{lamp:'#5BEFBE',glow:.55,glass:1,eyes:'happy',droop:0,left:'chip',x:''},
 needs:{lamp:'#FF8B5A',glow:.5,glass:.95,eyes:'wide',droop:0,left:'letter',x:''},
 unwell:{lamp:'#FF6B6B',glow:.28,glass:.55,eyes:'down',droop:1,left:'rest',x:'sweat'}};
export function tomteSvg(s: TomteMood, id: string, chip: string): string {const c=ST[s];let o='',late='';
o+=`<defs><radialGradient id="g${id}"><stop offset="0" stop-color="${c.lamp}" stop-opacity="${c.glow}"/><stop offset="1" stop-color="${c.lamp}" stop-opacity="0"/></radialGradient><radialGradient id="a${id}"><stop offset="0" stop-color="${c.lamp}" stop-opacity="${c.glow*.25}"/><stop offset="1" stop-color="${c.lamp}" stop-opacity="0"/></radialGradient></defs>`;
o+=`<circle cx="100" cy="130" r="110" fill="url(#a${id})" class="tm-halo tm-halo-ambient"/><ellipse cx="100" cy="220" rx="58" ry="7" fill="#000" opacity=".35"/>`;
o+=`<g class="body tm-body b-${s}">`;
o+=`<ellipse cx="80" cy="211" rx="16" ry="8" fill="${P.boot}"/><ellipse cx="120" cy="211" rx="16" ry="8" fill="${P.boot}"/>`;
o+=`<path d="M52 130 Q50 204 100 208 Q150 204 148 130 Z" fill="${P.coat}"/>`;
if(c.left==='rest'){o+=`<path d="M60 130 Q42 140 44 152" stroke="${P.coat}" stroke-width="14" stroke-linecap="round" fill="none"/><circle cx="44" cy="155" r="10" fill="${P.mit}"/>`}
else{o+=`<path d="M60 132 Q34 134 32 120" stroke="${P.coat}" stroke-width="14" stroke-linecap="round" fill="none"/>`;
 if(c.left==='chip'){late+=`<g class="tm-chip"><rect x="-12" y="88" width="62" height="22" rx="6" fill="#0f2a22" stroke="#31E0A3" stroke-width="1.6"/><text x="19" y="103" text-anchor="middle" font-family="ui-monospace,monospace" font-size="11" fill="#5BEFBE">${escapeXml(chip)}</text></g>`}
 else{late+=`<g class="tm-letter"><rect x="-6" y="80" width="44" height="30" rx="3" fill="#2a1d17" stroke="#FF8B5A" stroke-width="2"/><path d="M-6 82 L16 97 L38 82" stroke="#FF8B5A" stroke-width="2" fill="none" stroke-linejoin="round"/></g>`}
 late+=`<circle cx="32" cy="116" r="10" fill="${P.mit}"/>`}
o+=`<path d="M140 130 Q158 134 158 140" stroke="${P.coat}" stroke-width="14" stroke-linecap="round" fill="none"/>`;
o+=`<path d="M48 112 C44 152 60 198 100 204 C140 198 156 152 152 112 Z" fill="${P.beard}"/>`;
o+=`<g stroke="${P.beardS}" stroke-width="2" stroke-linecap="round" fill="none" opacity=".8"><path d="M78 150 q4 16 -2 30"/><path d="M122 150 q-4 16 2 30"/><path d="M100 160 q2 12 0 26"/><path d="M64 140 q2 12 -2 22"/><path d="M136 140 q-2 12 2 22"/></g>`;
o+=`<ellipse cx="100" cy="110" rx="42" ry="13" fill="${P.skin}"/>`;
const E=P.eye;
if(c.eyes==='closed')o+=`<g class="tm-eyes eyes-${s}" stroke="${E}" stroke-width="2.6" stroke-linecap="round" fill="none"><path d="M76 107 q6 5 12 0"/><path d="M112 107 q6 5 12 0"/></g>`;
if(c.eyes==='look')o+=`<g class="tm-eyes eyes-${s}"><circle cx="84" cy="108" r="3.8" fill="${E}"/><circle cx="120" cy="108" r="3.8" fill="${E}"/><circle cx="85.4" cy="106.6" r="1.2" fill="#fff"/><circle cx="121.4" cy="106.6" r="1.2" fill="#fff"/></g>`;
if(c.eyes==='happy')o+=`<g class="tm-eyes eyes-${s}" stroke="${E}" stroke-width="2.6" stroke-linecap="round" fill="none"><path d="M76 109 q6 -7 12 0"/><path d="M112 109 q6 -7 12 0"/></g>`;
if(c.eyes==='wide')o+=`<g class="tm-eyes eyes-${s}"><circle cx="82" cy="107" r="4.6" fill="${E}"/><circle cx="118" cy="107" r="4.6" fill="${E}"/><circle cx="83.6" cy="105.3" r="1.5" fill="#fff"/><circle cx="119.6" cy="105.3" r="1.5" fill="#fff"/></g>`;
if(c.eyes==='down')o+=`<g class="tm-eyes eyes-${s}"><circle cx="81" cy="110" r="3.2" fill="${E}"/><circle cx="119" cy="110" r="3.2" fill="${E}"/></g>`;
o+=`<ellipse cx="100" cy="118" rx="13" ry="12" fill="${P.nose}"/><ellipse cx="96" cy="113" rx="4" ry="3" fill="#fff" opacity=".35"/>`;
o+=`<path d="M100 124 C88 120 72 124 64 134 C78 137 92 134 100 128 C108 134 122 137 136 134 C128 124 112 120 100 124 Z" fill="${P.must}"/>`;
if(!c.droop){o+=`<path d="M34 104 C44 74 70 40 100 18 C106 13 114 14 114 22 C120 48 146 76 166 104 Z" fill="${P.cap}"/><path d="M50 96 C60 70 78 46 98 28" stroke="${P.capH}" stroke-width="3" fill="none" stroke-linecap="round" opacity=".6"/><circle cx="108" cy="17" r="7" fill="${P.beard}"/>`}
else{o+=`<path d="M34 104 C42 76 64 50 96 42 C124 36 148 46 156 66 C160 74 154 80 148 74 C142 66 134 64 130 70 C144 82 156 92 166 104 Z" fill="${P.cap}"/><path d="M50 96 C58 76 72 60 92 52" stroke="${P.capH}" stroke-width="3" fill="none" stroke-linecap="round" opacity=".6"/><circle cx="152" cy="77" r="7" fill="${P.beard}"/>`}
o+=`<path d="M32 100 C70 86 130 86 168 100 L168 110 C130 96 70 96 32 110 Z" fill="${P.capS}"/>`;
o+=`<g transform="translate(158 180) scale(1.25) translate(-158 -180)">`;o+=`<circle cx="158" cy="180" r="44" fill="url(#g${id})" class="tm-halo g-${s}"/><path d="M150 160 Q158 150 166 160" stroke="${P.frame}" stroke-width="2.5" fill="none"/>`;
o+=`<path d="M147 162 h22 l-3 6 h-16 Z" fill="${P.metal}"/><rect x="149" y="168" width="18" height="24" rx="4" fill="${c.lamp}" opacity="${c.glass}" class="glass g-${s}"/><ellipse cx="158" cy="181" rx="3.5" ry="6" fill="#fff" opacity="${c.glass*.7}" class="tm-flame g-${s}"/><rect x="149" y="168" width="18" height="24" rx="4" fill="none" stroke="${P.frame}" stroke-width="2"/><path d="M158 168 v24" stroke="${P.frame}" stroke-width="1.5"/><rect x="146" y="192" width="24" height="5" rx="2" fill="${P.metal}"/>`;
o+=`</g><circle cx="158" cy="143" r="10" fill="${P.mit}"/>`;o+=late;
if(c.x==='sparks')o+=`<g fill="#5BEFBE" class="sparks tm-sparks"><circle class="tm-spark" cx="150" cy="150" r="1.8"/><circle class="tm-spark" cx="172" cy="146" r="1.5"/><circle class="tm-spark" cx="164" cy="136" r="1.3"/></g>`;
if(c.x==='sweat')o+=`<path class="tm-sweat" d="M24 80 q-6 9 0 13 q6 -4 0 -13 Z" fill="${P.t2}"/>`;
o+=`</g>`;
if(c.x==='zz')o+=`<g font-family="ui-monospace,monospace" fill="${P.t3}" class="zz tm-zz"><text class="tm-zz-letter" x="160" y="40" font-size="16">z</text><text class="tm-zz-letter" x="174" y="24" font-size="12">z</text></g>`;
return `<svg viewBox="-28 0 256 232" width="100%" role="img" aria-label="Tomte, ${s}">${o}</svg>`}
