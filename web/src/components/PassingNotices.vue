<script setup lang="ts">
// The core's own stack of passing notices (ui/passing.ts), drawn by
// AppOverlays where the edition shows none of its own: one per page, in the
// window's bottom-right corner, the oldest at the bottom and each newer one
// above it, laid out by their real heights.
//
// Its two live regions exist from the page's start, visually hidden, since a
// region put in the page with its words already in it is often not read: a
// status for news, an alert for an error. Each announcement replaces the
// region's line (keyed), so the same words are said again.
//
// A notice's time is its life bar's CSS animation, never a timer: the bar's
// own animationend closes it. The time stops under a mouse, with the focus
// inside, and while the page is hidden (passing-paused on <html>, from the
// stack's mount). A busy notice draws a spinner and no bar, and stays until
// it is changed. Its words are text, never parsed as HTML.
import { onBeforeUnmount, onMounted } from 'vue'
import { t } from '../ui/i18n'
import { dropPassing, passingEntries, passingSaid, type PassingEntry, type PassingTone } from '../ui/passing'
import type { IconName } from './AppIcon.vue'
import AppIcon from './AppIcon.vue'

const ICONS: Record<PassingTone, IconName> = { success: 'check', info: 'info', warning: 'alert', danger: 'close' }
const PAUSED = 'passing-paused'

// A hidden page draws no frame, so the pause is applied at once (getAnimations resolves the styles):
// else a notice's time would run on while hidden and end the moment the page is seen again.
function followVisibility(): void {
  document.documentElement.classList.toggle(PAUSED, document.visibilityState === 'hidden')
  document.getAnimations?.()
}
onMounted(() => {
  followVisibility()
  document.addEventListener('visibilitychange', followVisibility)
})
onBeforeUnmount(() => {
  document.removeEventListener('visibilitychange', followVisibility)
  document.documentElement.classList.remove(PAUSED)
})

const timed = (entry: PassingEntry) => entry.life !== 'until-closed' && !entry.busy

/** The life bar's own animation ended: the notice's time ran out. Nothing else's end closes it. */
function ended(entry: PassingEntry, event: AnimationEvent): void {
  if (event.target === event.currentTarget && timed(entry)) dropPassing(entry.id)
}

/** A control that goes with its notice gives the focus to the page's content, the core's rule for one that goes away. */
function giveFocusBack(control: EventTarget | null): void {
  if (control && document.activeElement === control) document.getElementById('console-content')?.focus({ preventScroll: true })
}

function act(entry: PassingEntry, event: MouseEvent): void {
  if (!entry.action) return
  entry.action.run()
  giveFocusBack(event.currentTarget)
  dropPassing(entry.id)
}

function close(entry: PassingEntry, event: MouseEvent): void {
  giveFocusBack(event.currentTarget)
  dropPassing(entry.id)
}
</script>

<template>
  <div class="passing-notices">
    <div class="visually-hidden passing-said" role="status" aria-live="polite" aria-atomic="true"><span :key="passingSaid.status.n">{{ passingSaid.status.text }}</span></div>
    <div class="visually-hidden passing-said" role="alert" aria-live="assertive" aria-atomic="true"><span :key="passingSaid.alert.n">{{ passingSaid.alert.text }}</span></div>
    <div class="passing-stack">
      <div v-for="entry in passingEntries" :key="entry.id" class="passing-notice" :class="`is-${entry.tone}`" :data-tone="entry.tone">
        <span v-if="entry.busy" class="loading-spinner inline" aria-hidden="true"></span>
        <AppIcon v-else :name="ICONS[entry.tone]" :size="20" />
        <span class="passing-body"><strong v-if="entry.title" class="passing-title">{{ entry.title }}</strong> {{ entry.text }} <span v-if="entry.detail" class="passing-detail">{{ entry.detail }}</span></span>
        <button v-if="entry.action" type="button" class="passing-action" @click="act(entry, $event)">{{ entry.action.label }}</button>
        <button type="button" class="icon-btn passing-close" :aria-label="t('Dismiss')" @click="close(entry, $event)"><AppIcon name="close" :size="16" /></button>
        <span v-if="timed(entry)" :key="`${entry.life}:${entry.restart}`" class="passing-life" :data-life="entry.life" aria-hidden="true" @animationend="ended(entry, $event)"></span>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* Its own times and its tone, declared here: none is one of the palette's tokens. Colours come only
   from the palette, and never --warn or --warn-text (a yellow in the dark page): warning is the
   core's rust (--accent), info neutral. */
.passing-stack {
  --passing-short: 4s;
  --passing-normal: 6s;
  --passing-long: 10s;
  position: fixed;
  right: 16px;
  bottom: calc(16px + env(safe-area-inset-bottom, 0px));
  z-index: 60;
  display: flex;
  flex-direction: column-reverse;
  align-items: flex-end;
  gap: 8px;
  width: 26rem;
  max-width: calc(100% - 32px);
  pointer-events: none;
}
.passing-notice {
  --passing-tone: var(--text-dim);
  position: relative;
  width: max-content;
  max-width: 100%;
  min-height: 48px;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 4px 4px 4px 12px;
  overflow: hidden;
  border: 1px solid color-mix(in srgb, var(--passing-tone) 38%, transparent);
  border-radius: 12px;
  background: color-mix(in srgb, var(--passing-tone) 10%, var(--bg-raised));
  color: var(--text);
  font-size: 13px;
  line-height: 1.45;
  box-shadow: 0 8px 28px #0000001f;
  pointer-events: auto;
  animation: passing-enter .24s var(--ease);
}
.is-success { --passing-tone: var(--ok-text); }
.is-info { --passing-tone: var(--text-dim); }
.is-warning { --passing-tone: var(--accent); }
.is-danger { --passing-tone: var(--danger); }
.passing-notice > .app-icon { color: var(--passing-tone); }
.passing-body { flex: 1 1 auto; min-width: 0; overflow-wrap: anywhere; }
.passing-title { font-weight: 650; }
.passing-action { flex: none; min-height: 32px; padding: 0 10px; border-radius: 8px; color: var(--passing-tone); font-weight: 650; }
.passing-action:hover { text-decoration: underline; text-underline-offset: 2px; }
.passing-life {
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  height: 3px;
  background: var(--passing-tone);
  opacity: .55;
  transform-origin: left center;
  animation: passing-life var(--passing-normal) linear forwards;
}
.passing-life[data-life='short'] { animation-duration: var(--passing-short); }
.passing-life[data-life='long'] { animation-duration: var(--passing-long); }
.passing-notice:focus-within .passing-life,
:root.passing-paused .passing-life { animation-play-state: paused; }
@media (hover: hover) {
  .passing-notice:hover .passing-life { animation-play-state: paused; }
}
@keyframes passing-life { from { transform: scaleX(1); } to { transform: scaleX(0); } }
@keyframes passing-enter { from { opacity: 0; transform: translateY(12px); } }
@media (max-width: 599.98px) {
  .passing-stack { left: 12px; right: 12px; width: auto; max-width: none; align-items: stretch; }
  .passing-notice { width: auto; }
}
/* Nothing moves, and the bar is not drawn, though its time still runs (the spinner stands still: styles.css). */
@media (prefers-reduced-motion: reduce) {
  .passing-notice { animation: none; }
  .passing-life { visibility: hidden; }
}
</style>
