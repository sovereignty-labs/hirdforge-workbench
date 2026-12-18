// Reusable Playwright geometry & actionability assertions for the Workbench
// UI QA gate. Built for local agents (and CI) to reuse across new surfaces:
//
//   - assertNoButtonOverlap(page, containerSelector)
//       hover the container, then assert that every visible interactive
//       control inside it has ZERO pairwise bounding-box intersection area,
//       plus that a click at the geometric center of each button actually
//       hits that button (elementFromPoint actionability — catches rows
//       whose buttons overlap under the pointer or under an overlay).
//
//   - assertNoLeftClip(page, scrollContainerSelector, childSelector)
//       scroll the container to scrollLeft = 0 and assert the child's left
//       edge is never clipped off the container's left edge (tolerance 1px),
//       i.e. it never hides under a fixed rail / the viewport edge.
//
// Both helpers measure real getBoundingClientRect() geometry, not class or
// string greps, so a tactile/layout regression that unit tests miss still
// fails the gate.

// Visible = rendered (bounding box > 0) AND its own computed visibility is on.
// A row-action cluster that only fades in on hover is included once hover has
// run; a control that is `visibility: hidden`, `display: none`, or has a zero
// rect is excluded — the gate only judges what the operator can actually touch.
async function measureVisibleButtons(container) {
  return container.evaluate((el) => {
    const controls = [
      ...el.querySelectorAll(
        'button, a[href], [role="button"], input[type="checkbox"], input[type="radio"], select',
      ),
    ];
    const rects = [];
    for (const c of controls) {
      const r = c.getBoundingClientRect();
      if (r.width <= 0 || r.height <= 0) continue;
      const style = getComputedStyle(c);
      if (style.visibility === "hidden" || style.display === "none") continue;
      const label =
        c.getAttribute("aria-label") ||
        c.getAttribute("title") ||
        (c.textContent || "").trim().slice(0, 40) ||
        c.tagName.toLowerCase();
      rects.push({
        label,
        left: r.left,
        top: r.top,
        right: r.right,
        bottom: r.bottom,
        width: r.width,
        height: r.height,
      });
    }
    return rects;
  });
}

// Pairwise intersection area. Returns the list of overlapping pairs with
// their intersection area in px² so the failure message names the offenders.
function overlappingPairs(rects) {
  const out = [];
  for (let i = 0; i < rects.length; i++) {
    for (let j = i + 1; j < rects.length; j++) {
      const a = rects[i];
      const b = rects[j];
      const ox = Math.min(a.right, b.right) - Math.max(a.left, b.left);
      const oy = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
      if (ox > 0 && oy > 0) {
        out.push({ a: a.label, b: b.label, area: ox * oy });
      }
    }
  }
  return out;
}

// Hit-test each visible button's geometric center: elementFromPoint must
// resolve to the button itself or one of its descendants. A click landing on
// a neighbour (or an overlay) is an actionability failure even when the
// bounding boxes do not intersect (e.g. a transparent padding zone).
async function hitTestCenters(container, rects) {
  return container.evaluate((el, labels) => {
    const controls = [
      ...el.querySelectorAll(
        'button, a[href], [role="button"], input[type="checkbox"], input[type="radio"], select',
      ),
    ];
    const miss = [];
    let k = 0;
    for (const c of controls) {
      const r = c.getBoundingClientRect();
      if (r.width <= 0 || r.height <= 0) continue;
      const style = getComputedStyle(c);
      if (style.visibility === "hidden" || style.display === "none") continue;
      const label = labels[k] ?? "?";
      k++;
      const cx = Math.round(r.left + r.width / 2);
      const cy = Math.round(r.top + r.height / 2);
      const hit = document.elementFromPoint(cx, cy);
      if (!hit || (hit !== c && !c.contains(hit) && !hit.contains(c))) {
        miss.push({
          label,
          hit: hit
            ? (hit.getAttribute("aria-label") ||
              hit.getAttribute("title") ||
              (hit.textContent || "").trim().slice(0, 40) ||
              hit.tagName.toLowerCase())
            : "null",
        });
      }
    }
    return miss;
  }, rects.map((r) => r.label));
}

/**
 * Hover the container and assert zero bounding-box intersection area between
 * any pair of visible interactive controls inside it, plus geometric-center
 * hit-testing (actionability) for each visible control.
 *
 * @param {import("@playwright/test").Page} page
 * @param {string} containerSelector CSS selector of the container element.
 * @returns {Promise<void>} rejects with a descriptive Error on failure.
 */
async function assertNoButtonOverlap(page, containerSelector) {
  const container = page.locator(containerSelector).first();
  await container.hover();
  const rects = await measureVisibleButtons(container);
  if (rects.length === 0) {
    throw new Error(
      `assertNoButtonOverlap(${containerSelector}): no visible interactive controls found`,
    );
  }
  const overlaps = overlappingPairs(rects);
  if (overlaps.length > 0) {
    throw new Error(
      `assertNoButtonOverlap(${containerSelector}): overlapping visible controls (intersection area px²):\n` +
        overlaps
          .map((o) => `  ${o.a} ↔ ${o.b}: ${o.area.toFixed(1)}px²`)
          .join("\n"),
    );
  }
  const misses = await hitTestCenters(container, rects);
  if (misses.length > 0) {
    throw new Error(
      `assertNoButtonOverlap(${containerSelector}): geometric-center click does not hit the control:\n` +
        misses.map((m) => `  ${m.label} -> hit ${m.hit}`).join("\n"),
    );
  }
}

/**
 * Assert the child inside a scroll container is never clipped off its left
 * edge: scroll the container to scrollLeft = 0, then assert
 *   childRect.left >= containerRect.left - 1
 * (the child never hides under a fixed rail or the viewport edge).
 *
 * @param {import("@playwright/test").Page} page
 * @param {string} scrollContainerSelector CSS selector of the scroll container.
 * @param {string} childSelector CSS selector of the child inside the container.
 * @returns {Promise<void>} rejects with a descriptive Error on failure.
 */
async function assertNoLeftClip(page, scrollContainerSelector, childSelector) {
  const result = await page.evaluate(
    ([containerSel, childSel]) => {
      const sc = document.querySelector(containerSel);
      if (!sc) return { error: `scroll container not found: ${containerSel}` };
      sc.scrollLeft = 0;
      const child = sc.querySelector(childSel);
      if (!child) {
        return { error: `child not found inside container: ${childSel}` };
      }
      const cs = sc.getBoundingClientRect();
      const cr = child.getBoundingClientRect();
      return {
        containerLeft: cs.left,
        childLeft: cr.left,
        overflow: Math.max(0, cs.left - cr.left),
        scrollLeft: sc.scrollLeft,
      };
    },
    [scrollContainerSelector, childSelector],
  );
  if (result.error) {
    throw new Error(`assertNoLeftClip: ${result.error}`);
  }
  if (result.childLeft < result.containerLeft - 1) {
    throw new Error(
      `assertNoLeftClip(${scrollContainerSelector} > ${childSelector}): child left edge ` +
        `${result.childLeft.toFixed(1)}px is clipped ${result.overflow.toFixed(1)}px ` +
        `past the container left edge ${result.containerLeft.toFixed(1)}px (tolerance 1px)`,
    );
  }
}

module.exports = {
  assertNoButtonOverlap,
  assertNoLeftClip,
  // Exported for reuse / direct unit testing of the measurement itself.
  measureVisibleButtons,
  overlappingPairs,
};