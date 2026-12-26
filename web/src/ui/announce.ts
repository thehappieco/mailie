// What a screen reader should hear when something changes out of sight.
//
// A role="status" element created together with its text is often not read:
// screen readers watch live regions that already exist and announce what
// changes inside them. So the console keeps its regions mounted for its whole
// life (LiveRegion.vue, in AppOverlays.vue and inside every modal dialog,
// since a modal makes everything outside it inert) and changes only their
// text: a polite one for news, and an assertive one, for an error said
// through them (a passing notice's, under a modal dialog: ui/passing.ts).
//
// What a region holds stays in the page, where browsing reaches it, and every
// LiveRegion mounted later holds it too (a dialog opened afterwards). So an
// error leaves the assertive region ALERT_HOLD_MS after it was written, once
// a screen reader has taken it, and both regions are emptied at a change of
// person (clearAnnouncements, which ui/passing.ts runs as it clears the
// notices). Emptying a live region says nothing.

import { nextTick, ref, type Ref } from 'vue'

/** The text of every polite live region. Read by LiveRegion.vue; written only by announce(). */
export const announcement = ref('')

/** The text of every assertive live region: an error, said at once. Read by LiveRegion.vue; written only by announce(). */
export const alertAnnouncement = ref('')

/** How long a polite text is added to by one said `beside` it, rather than replaced: a screen reader may not have begun it. */
export const BESIDE_MS = 2_000

/** How long the assertive region keeps an error once written: a screen reader took it long before. */
export const ALERT_HOLD_MS = 7_000

/** Moves on at each clearAnnouncements: a write still waiting for its tick from before then is dropped. */
let epoch = 0
/** Moves on at each error written: only the latest one's hold empties the region. */
let alertWrites = 0
let alertTimer: ReturnType<typeof setTimeout> | undefined
/** What the polite region was last given, written yet or not, and when its first text was. */
let polite = { text: '', at: 0 }

/**
 * announce says text, politely unless assertive (an error). It clears the
 * region first and writes on the next tick, so the same sentence twice in a
 * row is still read twice. An error leaves its region ALERT_HOLD_MS later.
 *
 * A polite text replaces the one before, which is over by then or was of
 * something that changed since: how many suggestions there are, say. News that
 * is said only once (a person's notice) and may come with other such news asks
 * to be said `beside` it: added to what the region was given less than
 * BESIDE_MS before, so that neither is lost, and else as any other.
 */
export function announce(text: string, options: { readonly assertive?: boolean; readonly beside?: boolean } = {}): void {
  const assertive = options.assertive === true
  if (!assertive) {
    if (options.beside && polite.text && Date.now() - polite.at < BESIDE_MS) text = `${polite.text} ${text}`
    else polite.at = Date.now()
    polite.text = text
  }
  const region: Ref<string> = assertive ? alertAnnouncement : announcement
  const at = epoch
  region.value = ''
  void nextTick(() => {
    if (at !== epoch) return
    region.value = text
    if (!assertive) return
    const written = ++alertWrites
    clearTimeout(alertTimer)
    alertTimer = setTimeout(() => { if (written === alertWrites && at === epoch) alertAnnouncement.value = '' }, ALERT_HOLD_MS)
  })
}

/** Empties both regions and drops what waits to be written in them: a change of person, as ui/passing.ts clears the notices. */
export function clearAnnouncements(): void {
  epoch++
  clearTimeout(alertTimer)
  polite.text = ''
  announcement.value = ''
  alertAnnouncement.value = ''
}
