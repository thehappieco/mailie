// What a screen reader should hear when something changes out of sight.
//
// A role="status" element created together with its text is often not read:
// screen readers watch live regions that already exist and announce what
// changes inside them. So the console keeps its regions mounted for its whole
// life (LiveRegion.vue, in AppOverlays.vue and inside every modal dialog,
// since a modal makes everything outside it inert) and changes only their
// text: a polite one for news, and an assertive one, for an error said
// through them (a passing notice's, under a modal dialog: ui/passing.ts).

import { nextTick, ref, type Ref } from 'vue'

/** The text of every polite live region. Read by LiveRegion.vue; written only by announce(). */
export const announcement = ref('')

/** The text of every assertive live region: an error, said at once. Read by LiveRegion.vue; written only by announce(). */
export const alertAnnouncement = ref('')

/**
 * announce says text, politely unless assertive (an error). It clears the
 * region first and writes on the next tick, so the same sentence twice in a
 * row is still read twice.
 */
export function announce(text: string, options: { readonly assertive?: boolean } = {}): void {
  const region: Ref<string> = options.assertive ? alertAnnouncement : announcement
  region.value = ''
  void nextTick(() => { region.value = text })
}
