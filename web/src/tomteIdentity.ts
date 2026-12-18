// Per-Tomte deterministic visual identity (Wave 1B): a stable hue per Tomte
// so Chuck, Val, Floki, Danny, Oracle, and Hagrid are immediately
// distinguishable at a glance in the rail, hero, and Stage.
//
// The hue is derived from the Tomte id (FNV-1a) — deterministic, zero
// randomness, zero hardcoded colors in CSS: the token is an HSL angle
// consumed by color-mix() against the locked theme tokens, so both skins
// stay legible and the conformance gate (no hex literals) stays green.

import type { CSSProperties } from "react";

/** Stable 0..359 hue for a Tomte id (FNV-1a 32-bit, mod 360). */
export function tomteHue(id: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < id.length; i++) {
    h ^= id.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return Math.abs(h) % 360;
}

/** CSS custom properties that carry this Tomte's identity accent. */
export function tomteIdentityVars(id: string): CSSProperties {
  return {
    ["--tm-id-h" as string]: `${tomteHue(id)}deg`,
  } as CSSProperties;
}

/** First word of a name — "Chuck Norse" -> "Chuck". Never empty. */
export function firstName(name: string): string {
  const trimmed = name.trim();
  if (trimmed === "") return "Tomte";
  const [first] = trimmed.split(/\s+/);
  return first ?? trimmed;
}
