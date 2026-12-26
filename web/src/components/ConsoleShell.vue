<script lang="ts">
import type { Component } from 'vue'
import type { IconName } from './AppIcon.vue'

export interface ConsoleSection {
  id: string
  label: string
  /** The line under the header, saying what the section is for. */
  description: string
  icon: IconName
  component: Component
  /** A number beside the label, when there is one to show. */
  count?: number
  /**
   * Whose the section is: the workspace shown's (the default), whose name the
   * header's breadcrumb then carries, or the person's own, the same in every
   * workspace (their account, their API keys), where it names none.
   */
  scope?: 'workspace' | 'person'
}

/** A place the frame links to rather than holds: another page, of this origin or another, opened in this tab. */
export interface ConsoleLink {
  id: string
  label: string
  icon: IconName
  href: string
}

/** Links the frame draws after its sections, as a group of their own under a name. */
export interface ConsoleLinks {
  /** The group's name, shown above it and naming its navigation. */
  label: string
  items: ConsoleLink[]
}
</script>

<script setup lang="ts">
// The console's frame, which every edition's console is built on: a sidebar
// of the sections the edition declares as data, a header, and the sections
// themselves, mounted the first time they are visited and kept alive after
// that. Below 760 px the sidebar becomes a drawer. The edition decides which
// sections exist (a list that may change while the console is open: a
// section that goes away takes the person home), which one is the person's
// own account, and where the console opens once it knows the person's
// mailboxes; and what the frame is called (edition().shell): the open
// edition's is a console, another's may be an app. An edition whose person's
// own settings are elsewhere names no account section: the sidebar's foot
// then says who is signed in, as text, and keeps signing out; and it may link
// to those places, as a group of plain links after the sections (links),
// which the frame draws and never holds. Anything else the edition keeps on
// screen across sections goes in the default slot.
//
// While the console is on screen it keeps the console going (useConsoleFrame,
// state/consoleFrame.ts: the person's workspaces, the mailboxes of the one
// shown, the providers, where the person stands on sync and on actions, the
// event stream). The workspace shown is chosen in the sidebar
// (WorkspaceSwitcher) once there is more than one; every section's lists
// follow it, and the header names it on the sections that are a workspace's:
// never on the person's own (scope 'person', and the account section
// always), which no workspace holds. When it goes away from under the
// person, or they join a team, a line above the section says so; and above
// every section, the person's notices (PersonNotices): a mailbox they read
// that someone else removed, or whose sync they turned off; then the
// edition's own, when it has any (Edition.notices). The panels' look is
// ui/surface.css's, under the root's console-surface class.
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { edition } from '../edition'
import { accounts } from '../state/accounts'
import { useConsoleFrame } from '../state/consoleFrame'
import { server } from '../state/connection'
import { session, signOut } from '../state/session'
import { currentWorkspace, workspaces } from '../state/workspaces'
import { workspaceName } from '../ui/access'
import { initials } from '../ui/format'
import { t } from '../ui/i18n'
import AppearanceMenu from './AppearanceMenu.vue'
import AppIcon from './AppIcon.vue'
import BrandLockup from './BrandLockup.vue'
import ConsoleDialog from './ConsoleDialog.vue'
import PersonNotices from './PersonNotices.vue'
import WorkspaceSwitcher from './WorkspaceSwitcher.vue'

const props = defineProps<{
  sections: ConsoleSection[]
  /** Where the console opens, and where it goes when the section shown goes away. */
  home: string
  /** The person's own section: the profile button in the sidebar and the header opens it. Without one, the sidebar's foot says who is signed in, and opens nothing. */
  account?: string
  /** Places elsewhere, linked after the sections under a name of their own (in the sidebar and in the drawer). */
  links?: ConsoleLinks
  /** Once, when the first list of mailboxes arrives and nobody has picked a section yet: where to go instead of home. */
  landing?: () => string | undefined
}>()

const section = ref(props.home)
const visited = ref(new Set<string>([props.home]))
/** The person chose a section; the console stops choosing for them. */
let navigated = false
const mobileNav = ref(false)
const content = ref<HTMLElement>()
const signingOut = ref(false)
const current = computed(() => props.sections.find(item => item.id === section.value) ?? props.sections[0]!)
const accountLabel = computed(() => props.sections.find(item => item.id === props.account)?.label ?? '')
/** The person's own section, when the edition has one here and it is listed. */
const hasAccount = computed(() => !!props.account && props.sections.some(item => item.id === props.account))
const linkItems = computed(() => props.links?.items ?? [])
const profileName = computed(() => session.user?.name || session.user?.email || '')
/** What the edition calls what this frame holds: the breadcrumb's root. */
const rootLabel = computed(() => edition().shell.rootLabel())
/** The lockup's name: the product, and the edition's root beside it unless the root is the product itself. */
const brandLabel = computed(() => rootLabel.value === 'Mailie' ? 'Mailie' : `Mailie · ${rootLabel.value}`)
const navLabel = computed(() => edition().shell.navLabel())
/** The edition's own brand and appearance control, drawn instead of the core's lockup and menu when it has them. */
const { brand, appearance } = edition().look ?? {}
/** The edition's own notices to the person, drawn after the core's. */
const { notices } = edition()
/** The section shown is the person's own, not the workspace's: their account, or one the edition says is theirs. */
const personSection = computed(() => current.value.scope === 'person' || current.value.id === props.account)
/** The workspace shown, named in the header once there is more than one to tell apart, on a section that is the workspace's. */
const workspaceLabel = computed(() => workspaces.list.length > 1 && !personSection.value ? workspaceName(currentWorkspace()) : '')

function show(id: string | undefined) {
  if (!id) return
  navigated = true
  section.value = id
  mobileNav.value = false
  visited.value.add(id)
  void nextTick(() => content.value?.scrollTo({ top: 0 }))
}

async function leave() {
  if (signingOut.value) return
  signingOut.value = true
  mobileNav.value = false
  try { await signOut() } finally { signingOut.value = false }
}

function landed() {
  const target = navigated ? undefined : props.landing?.()
  if (target && section.value === props.home && props.sections.some(item => item.id === target)) {
    section.value = target
    visited.value.add(target)
  }
  navigated = true
}
watch(() => accounts.loaded, loaded => { if (loaded) landed() })
watch(() => props.sections.some(item => item.id === section.value), present => { if (!present) section.value = props.home })
// Mailboxes known already (a console shown again): where to land is known now.
onMounted(() => { if (accounts.loaded) landed() })

/** What changed about the person's workspaces: one they are no longer in, or one they just joined. */
const { workspaceNotice, dismissWorkspaceNotice } = useConsoleFrame()
</script>

<template>
  <a class="skip-link" href="#console-content" @click.prevent="content?.focus()">{{ t('Skip to content') }}</a>
  <div class="console console-app console-surface">
    <aside class="console-sidebar" :aria-label="navLabel">
      <div class="console-brand"><component :is="brand" v-if="brand" place="menu" :label="brandLabel" /><BrandLockup v-else :size="34" animate="load" :label="brandLabel" /></div>
      <WorkspaceSwitcher />
      <nav class="console-nav" :aria-label="t('Sections')">
        <button v-for="item in sections" :key="item.id" type="button" class="console-nav-item"
          :class="{ active: section === item.id }" :aria-current="section === item.id ? 'page' : undefined"
          @click="show(item.id)">
          <AppIcon :name="item.icon" :size="20" /><span>{{ item.label }}</span>
          <span v-if="item.count !== undefined" class="nav-count">{{ item.count }}</span>
        </button>
      </nav>
      <nav v-if="linkItems.length" class="console-nav console-links" :aria-label="links?.label">
        <p class="console-links-label" aria-hidden="true">{{ links?.label }}</p>
        <a v-for="item in linkItems" :key="item.id" class="console-nav-item" :href="item.href"><AppIcon :name="item.icon" :size="20" /><span>{{ item.label }}</span></a>
      </nav>
      <div class="console-profile">
        <button v-if="hasAccount" type="button" class="profile-trigger" :aria-label="accountLabel" @click="show(account)"><span class="profile-initials" aria-hidden="true">{{ initials(profileName) }}</span><span class="profile-text"><strong>{{ profileName }}</strong><small>{{ session.user?.email }}</small></span><AppIcon name="chevron-right" :size="15" /></button>
        <div v-else class="profile-who"><span class="profile-initials" aria-hidden="true">{{ initials(profileName) }}</span><span class="profile-text"><strong>{{ profileName }}</strong><small>{{ session.user?.email }}</small></span></div>
        <button class="profile-signout" type="button" :disabled="signingOut" @click="leave"><AppIcon name="logout" :size="17" /><span>{{ t('Sign out') }}</span></button>
      </div>
    </aside>

    <div class="console-main">
      <header class="console-header">
        <button class="icon-btn mobile-menu" type="button" :aria-label="t('Open menu')" aria-haspopup="dialog" :aria-expanded="mobileNav" @click="mobileNav = true"><AppIcon name="menu" :size="23" /></button>
        <div class="grow"><div class="console-breadcrumb">{{ rootLabel }} <span>/</span> <template v-if="workspaceLabel">{{ workspaceLabel }} <span>/</span>{{ ' ' }}</template>{{ current.label }}</div><h1>{{ current.label }}</h1></div>
        <component :is="appearance" v-if="appearance" />
        <AppearanceMenu v-else />
        <button v-if="hasAccount" class="mobile-profile" type="button" :aria-label="accountLabel" @click="show(account)"><span aria-hidden="true">{{ initials(profileName) }}</span></button>
      </header>

      <main id="console-content" ref="content" class="console-content" tabindex="-1" :aria-label="current.label">
        <div class="console-section-intro"><p>{{ current.description }}</p><span class="connection-label" :class="{ connected: server.reachable }" role="status"><i aria-hidden="true" />{{ server.reachable ? t('Server connected') : t('No connection to the server') }}</span></div>
        <!-- Said by the live region (ui/announce.ts) as it appears. -->
        <p v-if="workspaceNotice" class="note workspace-notice"><AppIcon name="info" :size="17" /><span class="grow">{{ workspaceNotice }}</span><button class="icon-btn" type="button" :aria-label="t('Dismiss')" @click="dismissWorkspaceNotice"><AppIcon name="close" :size="16" /></button></p>
        <PersonNotices />
        <component :is="notices" v-if="notices" />
        <template v-for="item in sections" :key="item.id">
          <component :is="item.component" v-if="visited.has(item.id)" v-show="section === item.id" />
        </template>
      </main>
    </div>

    <slot />

    <ConsoleDialog v-if="mobileNav" title="Mailie" drawer @close="mobileNav = false">
      <div class="mobile-navigation">
        <WorkspaceSwitcher />
        <nav class="console-nav" :aria-label="t('Sections')"><button v-for="item in sections" :key="item.id" type="button" class="console-nav-item" :class="{ active: section === item.id }" :aria-current="section === item.id ? 'page' : undefined" @click="show(item.id)"><AppIcon :name="item.icon" :size="21" /><span>{{ item.label }}</span><span v-if="item.count !== undefined" class="nav-count">{{ item.count }}</span></button></nav>
        <nav v-if="linkItems.length" class="console-nav console-links" :aria-label="links?.label">
          <p class="console-links-label" aria-hidden="true">{{ links?.label }}</p>
          <a v-for="item in linkItems" :key="item.id" class="console-nav-item" :href="item.href"><AppIcon :name="item.icon" :size="21" /><span>{{ item.label }}</span></a>
        </nav>
        <div class="mobile-account-area">
          <button v-if="hasAccount" type="button" class="profile-trigger" @click="show(account)"><span class="profile-initials" aria-hidden="true">{{ initials(profileName) }}</span><span class="profile-text"><strong>{{ profileName }}</strong><small>{{ session.user?.email }}</small></span></button>
          <div v-else class="profile-who"><span class="profile-initials" aria-hidden="true">{{ initials(profileName) }}</span><span class="profile-text"><strong>{{ profileName }}</strong><small>{{ session.user?.email }}</small></span></div>
          <button class="console-nav-item" type="button" :disabled="signingOut" @click="leave"><AppIcon name="logout" :size="20" />{{ t('Sign out') }}</button>
        </div>
      </div>
    </ConsoleDialog>
  </div>
</template>

<style scoped>
.console-app { height: 100%; display: grid; grid-template-columns: 236px minmax(0, 1fr); color: var(--text); background: var(--bg); overflow: hidden; }
.console-sidebar { min-width: 0; display: flex; flex-direction: column; gap: 26px; padding: 28px 16px 18px; background: var(--bg-panel); border-right: 1px solid var(--console-border); overflow: auto; }
.console-brand { display: flex; align-items: center; gap: 10px; padding: 0 12px; }
.console-nav { display: flex; flex-direction: column; gap: 5px; }
.console-nav-item { display: flex; gap: 12px; align-items: center; width: 100%; min-height: 44px; padding: 10px 12px; border-radius: 9px; color: var(--text-dim); font-size: 13px; font-weight: 550; text-align: left; white-space: nowrap; }
.console-nav-item:hover:not(:disabled) { background: var(--bg-hover); color: var(--text); }
.console-nav-item.active { background: var(--console-tint); color: var(--console-accent); font-weight: 650; }
a.console-nav-item { text-decoration: none; }
.console-links-label { margin: 0 0 3px; padding: 0 12px; color: var(--text-faint); font-size: 11px; font-weight: 600; }
.console-nav-item:focus-visible, .profile-trigger:focus-visible, .profile-signout:focus-visible, .mobile-profile:focus-visible { outline: 2px solid var(--console-accent); outline-offset: 2px; }
.nav-count { margin-left: auto; padding: 1px 6px; font-size: 11px; border-radius: 5px; background: var(--bg-panel); color: var(--text-dim); font-weight: 550; }
.console-profile { margin-top: auto; padding: 14px 0 0; border-top: 1px solid var(--console-border); display: grid; gap: 8px; }
.profile-signout { display: flex; align-items: center; gap: 10px; min-height: 36px; padding: 8px 4px; color: var(--text-dim); font-size: 12px; text-align: left; border-radius: 8px; }
.profile-signout:hover:not(:disabled) { color: var(--text); }
.console-main { display: flex; flex-direction: column; min-height: 0; min-width: 0; }
.console-header { display: flex; align-items: center; gap: 12px; min-height: 96px; padding: 20px 36px; border-bottom: 1px solid var(--console-border); background: var(--bg-panel); flex-shrink: 0; }
.console-breadcrumb { font-size: 11px; color: var(--text-dim); overflow: hidden; white-space: nowrap; text-overflow: ellipsis; }
.console-breadcrumb span { margin: 0 7px; color: var(--text-faint); }
/* A title wider than the room an edition's header controls leave it (a phone, a long word) breaks inside the word, hyphenated where the page's language allows, rather than running under them. */
.console-header h1 { margin: 7px 0 0; font-size: 25px; font-weight: 650; letter-spacing: -.7px; line-height: 1.15; overflow-wrap: anywhere; hyphens: auto; }
.mobile-menu, .mobile-profile { display: none; }
.mobile-profile { width: 36px; height: 36px; min-width: 36px; aspect-ratio: 1; flex-shrink: 0; padding: 0; border: 0; overflow: hidden; border-radius: 50%; background: var(--accent-dim); color: var(--accent); font-weight: 600; font-size: 13px; }
.profile-trigger, .profile-who { display: flex; gap: 10px; align-items: center; min-width: 0; flex: 1; text-align: left; padding: 7px 4px; border-radius: 10px; color: var(--text-dim); }
.profile-trigger:hover { background: var(--bg-hover); }
.profile-initials { width: 35px; height: 35px; border-radius: 50%; flex: none; display: grid; place-items: center; background: var(--accent-dim); color: var(--accent); font-size: 13px; font-weight: 600; }
.profile-text { min-width: 0; flex: 1; }
.profile-text strong, .profile-text small { display: block; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.profile-text strong { font-size: 12px; font-weight: 600; color: var(--text); }
.profile-text small { font-size: 11px; color: var(--text-dim); margin-top: 3px; }
.mobile-navigation { display: flex; flex-direction: column; gap: 22px; min-height: 70dvh; }
.mobile-navigation .console-nav-item { min-height: 48px; }
.mobile-account-area { margin-top: auto; border-top: 1px solid var(--line); padding-top: 14px; display: grid; gap: 12px; }
.mobile-account-area .profile-trigger, .mobile-account-area .profile-who { padding: 10px; }
.console-content { padding: 28px 36px 48px; min-height: 0; overflow-y: auto; overscroll-behavior: contain; scrollbar-gutter: stable; }
.console-content:focus { outline: none; }
.console-section-intro { display: flex; align-items: flex-start; justify-content: space-between; gap: 16px; }
.workspace-notice { display: flex; align-items: center; gap: 10px; margin-bottom: 0; }
.workspace-notice span { overflow-wrap: anywhere; }
.workspace-notice .icon-btn { min-width: 32px; min-height: 32px; padding: 4px; margin: -6px -6px -6px 0; color: inherit; }
.mobile-navigation :deep(.workspace-switcher) { padding: 0; }
/* In the sidebar the select is as wide as the sections below it, so a team's name and the person's role there fit; its label lines up with their text. */
.console-sidebar :deep(.workspace-switcher) { padding: 0; }
.console-sidebar :deep(.workspace-switcher label) { padding: 0 12px; }
.console-section-intro p { color: var(--text-dim); font-size: 13px; margin: 0; line-height: 1.6; }
.connection-label { display: flex; align-items: center; gap: 6px; color: var(--text-dim); font-size: 11px; flex-shrink: 0; margin-top: 3px; }
.connection-label i { width: 6px; height: 6px; border-radius: 50%; background: var(--danger); flex-shrink: 0; }
.connection-label.connected i { background: var(--ok); }
@media (max-width: 1020px) {
  .console-app { grid-template-columns: 208px minmax(0, 1fr); }
  .console-sidebar { padding: 22px 12px 16px; }
  .console-header { padding: 20px 24px; }
  .console-content { padding: 24px; }
  .connection-label { display: none; }
}
@media (max-width: 760px) {
  .console-app { display: flex; }
  .console-sidebar { display: none; }
  .console-main { flex: 1; }
  .console-header { min-height: 78px; padding: 14px; gap: 10px; }
  .console-header h1 { font-size: 20px; margin-top: 5px; }
  .console-breadcrumb { font-size: 10px; }
  .console-breadcrumb > span { margin: 0 4px; }
  .mobile-menu { display: grid; place-items: center; flex: none; }
  .mobile-profile { display: grid; place-items: center; flex: none; }
  .console-header :deep(.appearance-trigger) { padding: 8px; }
  .console-content { padding: 18px 14px calc(28px + env(safe-area-inset-bottom)); scrollbar-gutter: auto; }
  .console-section-intro p { font-size: 12px; }
}
</style>
