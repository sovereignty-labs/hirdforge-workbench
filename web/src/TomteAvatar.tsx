import { useEffect, useId, useMemo, useState } from "react";
import { tomteSvg, type TomteMood } from "./tomte";
import { tomteIdentityVars } from "./tomteIdentity";
import asleepSprite from "./assets/tomte/asleep.webp";
import workingSprite from "./assets/tomte/working.webp";
import doneSprite from "./assets/tomte/done.webp";
import needsSprite from "./assets/tomte/needs.webp";
import unwellSprite from "./assets/tomte/unwell.webp";
import speakingSprite from "./assets/tomte/speaking.webp";
import asleepAnimSprite from "./assets/tomte/asleep-anim.webp";
import workingAnimSprite from "./assets/tomte/working-anim.webp";
import doneAnimSprite from "./assets/tomte/done-anim.webp";
import needsAnimSprite from "./assets/tomte/needs-anim.webp";
import unwellAnimSprite from "./assets/tomte/unwell-anim.webp";
import speakingAnimSprite from "./assets/tomte/speaking-anim.webp";
// Dedicated mood-animation sheet (tm-* hooks emitted by tomte.ts plus the
// sprite keyframes below); it only moves and dims visuals, never recolours
// the fixed body palette.
import "./tomteAnimation.css";

const LABEL: Record<TomteMood, string> = {
  asleep: "asleep",
  working: "working",
  done: "done",
  needs: "needs you",
  unwell: "unwell",
};

/** Transparent WebP sprite per mood — the ultra-cute animated lane. */
const TOMTE_SPRITES: Record<TomteMood, string> = {
  asleep: asleepSprite,
  working: workingSprite,
  done: doneSprite,
  needs: needsSprite,
  unwell: unwellSprite,
};

/** Transparent 3D animated WebP loop per mood (12 fps, seamless 3.5 s). */
const TOMTE_ANIMATED_SPRITES: Record<TomteMood, string> = {
  asleep: asleepAnimSprite,
  working: workingAnimSprite,
  done: doneAnimSprite,
  needs: needsAnimSprite,
  unwell: unwellAnimSprite,
};

/** Static headset sprite for the on-call chat pose. */
const TOMTE_SPEAKING_SPRITE = speakingSprite;

/** Animated headset loop for the on-call chat pose. */
const TOMTE_SPEAKING_ANIMATED_SPRITE = speakingAnimSprite;

export { TOMTE_SPRITES, TOMTE_ANIMATED_SPRITES, TOMTE_SPEAKING_SPRITE, TOMTE_SPEAKING_ANIMATED_SPRITE };

/** Minimum sprite size that plays the animated 3D WebP loop; smaller icons
 *  (e.g. the 28px rail) stay on the lightweight static sprite. */
const ANIMATED_MIN_SIZE = 40;

/** Pure sprite pick: animated 3D WebP loops activate when `size >= 40` AND
 *  the user does not prefer reduced motion; speaking swaps in the headset
 *  sprite (animated or static to match). Exported for tests. */
export function tomteSpriteSrc(
  mood: TomteMood,
  size: number,
  speaking: boolean,
  reducedMotion: boolean,
): string {
  const animated = size >= ANIMATED_MIN_SIZE && !reducedMotion;
  if (speaking) {
    return animated ? TOMTE_SPEAKING_ANIMATED_SPRITE : TOMTE_SPEAKING_SPRITE;
  }
  return animated ? TOMTE_ANIMATED_SPRITES[mood] : TOMTE_SPRITES[mood];
}

/** True when the animated WebP lane should be active for this sprite. */
export function tomteSpriteAnimated(size: number, reducedMotion: boolean): boolean {
  return size >= ANIMATED_MIN_SIZE && !reducedMotion;
}

/** Live `prefers-reduced-motion` state, SSR/jsdom-safe: returns false when
 *  there is no window or no matchMedia (renderToStaticMarkup, Vitest node). */
export function usePrefersReducedMotion(): boolean {
  const [reduced, setReduced] = useState(false);
  useEffect(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
      return;
    }
    const mq = window.matchMedia("(prefers-reduced-motion: reduce)");
    setReduced(mq.matches);
    const onChange = (e: MediaQueryListEvent) => setReduced(e.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);
  return reduced;
}

/** Mood dot colors ride on the same locked tokens as the rest of the UI. */
const MOOD_VAR: Record<TomteMood, string> = {
  asleep: "var(--text-3)",
  working: "var(--accent)",
  done: "var(--good)",
  needs: "var(--warn)",
  unwell: "var(--crit)",
};

export function TomteMoodDot({ mood }: { mood: TomteMood }) {
  return (
    <span
      className="tm-mood-dot"
      data-mood={mood}
      aria-hidden="true"
      style={{ background: MOOD_VAR[mood] }}
    />
  );
}

export function Tomte({
  mood,
  chip = "done",
  size = 120,
  className,
  speaking = false,
  variant = "sprite",
  showParticles = true,
  identityId,
}: {
  mood: TomteMood;
  // Text on the chip the tomte holds when done (SVG variant).
  chip?: string;
  size?: number;
  className?: string;
  // Rhythmic talk bounce (sprite variant).
  speaking?: boolean;
  // "sprite" = animated WebP lane (default); "svg" = legacy tomteSvg lane.
  variant?: "sprite" | "svg";
  // Floating mood particles around the sprite (sleep z's, lantern spark,
  // celebratory sparkles).
  showParticles?: boolean;
  // Tomte id: carries the deterministic --tm-id-h identity hue so the
  // sprite halo tints per Tomte (rail, hero, Stage) at a glance.
  identityId?: string;
}) {
  const id = useId().replace(/[^a-zA-Z0-9]/g, "");
  const svg = useMemo(() => tomteSvg(mood, id, chip), [mood, id, chip]);
  const prefersReducedMotion = usePrefersReducedMotion();

  if (variant === "svg") {
    return (
      <span
        className={"tomte" + (className ? " " + className : "")}
        data-tomte={mood}
        role="img"
        aria-label={`Tomte, ${LABEL[mood]}`}
        style={{ width: size }}
        dangerouslySetInnerHTML={{ __html: svg }}
      />
    );
  }

  // Animated 3D WebP loops activate on roomy sprites only (Hero 112px,
  // Stage 64-96px, HeldCard 46px); tiny rail icons and reduced-motion users
  // stay on the crisp static sprite.
  const animated = tomteSpriteAnimated(size, prefersReducedMotion);
  const src = tomteSpriteSrc(mood, size, speaking, prefersReducedMotion);

  const speakingCls = speaking ? " tm-sprite-speaking" : "";
  return (
    <span
      className={
        "tomte tm-sprite-wrap tm-sprite-mood-" + mood + speakingCls + (animated ? " tm-sprite-animated" : "") + (className ? " " + className : "")
      }
      data-tomte={mood}
      data-tomte-animated={animated ? "true" : undefined}
      role="img"
      aria-label={`Tomte, ${LABEL[mood]}`}
      style={{
        width: size,
        height: size,
        ...(identityId
          ? tomteIdentityVars(identityId)
          : {}),
      }}
    >
      <span
        className="tm-sprite-halo"
        aria-hidden="true"
        data-mood={mood}
        data-tomte-identity={identityId ? "true" : undefined}
      />
      <img
        src={src}
        alt=""
        className={"tm-sprite-img tm-sprite-img-" + mood}
        draggable={false}
        width={size}
        height={size}
      />
      {showParticles ? <SpriteParticles mood={mood} /> : null}
    </span>
  );
}

/** Floating ambient particles per mood; purely decorative. */
function SpriteParticles({ mood }: { mood: TomteMood }) {
  if (mood === "asleep") {
    return (
      <span className="tm-particles tm-particles-asleep" aria-hidden="true">
        <span className="tm-p-zz tm-p-zz-1">z</span>
        <span className="tm-p-zz tm-p-zz-2">z</span>
        <span className="tm-p-zz tm-p-zz-3">z</span>
      </span>
    );
  }
  if (mood === "working") {
    return (
      <span className="tm-particles tm-particles-working" aria-hidden="true">
        <span className="tm-p-spark tm-p-spark-1" />
        <span className="tm-p-spark tm-p-spark-2" />
      </span>
    );
  }
  if (mood === "done") {
    return (
      <span className="tm-particles tm-particles-done" aria-hidden="true">
        <span className="tm-p-sparkle tm-p-sparkle-1" />
        <span className="tm-p-sparkle tm-p-sparkle-2" />
        <span className="tm-p-sparkle tm-p-sparkle-3" />
      </span>
    );
  }
  return null;
}