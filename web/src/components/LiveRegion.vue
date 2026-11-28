<script setup lang="ts">
// Mounted once for the page and once inside each modal dialog; never behind a
// v-if, or it would be created together with the text it is meant to announce.
// Two regions: a polite one for news, and an assertive one for an error. The
// assertive one takes no role="alert", so that an alert on the page stays an
// error the page shows. Each carries data-live-region, the mark of a region
// announce() writes: ui/passing.ts tells by it a dialog that hears what is
// said from one that does not (another live region of a dialog's own is
// written by nothing of the core's).
import { alertAnnouncement, announcement } from '../ui/announce'
</script>

<template>
  <div class="visually-hidden" role="status" aria-live="polite" aria-atomic="true" data-live-region="polite">{{ announcement }}</div>
  <div class="visually-hidden" aria-live="assertive" aria-atomic="true" data-live-region="assertive">{{ alertAnnouncement }}</div>
</template>
