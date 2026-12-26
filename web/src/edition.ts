// What an edition of the console brings to the core.
//
// The core (everything under src/) is what every edition of the console
// shares: signing in, the session, connecting mailboxes and their sync, API
// keys, the person's permissions, the event stream, and the frame.
// An edition is the rest: the console shown once someone is signed in, with
// its own sections, and the texts a person agrees to, which belong to
// whoever runs the server. An edition builds on this core from its own
// project, through an alias, and configures it before mounting. The core
// ships none: a self-hosted server has no web console (platform decision
// 0063), and the core's specs run under one of their own (test/edition.ts).
//
// A few fields are read by no screen of the core since the open console's
// panels went with it: an edition reads them itself, or sets them for its
// own specs. Each says so.
//
// A text a person agrees to travels with its revision. The core sends the
// revision of the text it showed, never the one the server names: when the
// server names another, the page offers a reload instead of an agreement.

import type { Component } from 'vue'
import { addCatalogs, setOfferedLocales, type Catalog, type Locale } from './ui/i18n'
import { setPassingNotices, type PassingNotices } from './ui/passing'
import { setPreferenceStore, type PreferenceStore } from './ui/preferences'

/** A text a person agrees to, and the revision the server knows it by (MAIL_CONSENT_VERSION_*). */
export interface AgreementText {
  version: string
  /** The text itself. Its words are what the person agrees to: change them only with a new version. */
  component: Component
}

/**
 * What a step-up is asked for (docs/key-scheme.md section 11; state/stepUp.ts):
 * linking a mailbox ('link'), giving Read with a grant ('grant'), or writing
 * or handing on a mailbox's key ('key').
 */
export type StepUpReason = 'link' | 'grant' | 'key'

/** Where the frame draws the brand: atop the sidebar ('menu'), and atop the signed-out card ('card'). */
export type BrandPlace = 'menu' | 'card'

/** A permission's text, and what the core says when it is not the one the server asks about. */
export interface PermissionText extends AgreementText {
  /** The server asks about another revision than this page carries: it changed while the page was open. */
  changedWhileOpen(): string
  /** The person agreed to an older revision, on date (already formatted). */
  changedSince(date: string): string
}

export interface Edition {
  /** What a signed-in person sees: the edition's sections, built on components/ConsoleShell.vue. The edition's own root draws it. */
  console: Component
  /**
   * What sync stores: agreed to before anything from a mailbox is kept. One
   * revision, drawn two ways: takes `team` (the name of the team an owner or
   * an admin agrees to it for, on the team's behalf: connecting a mailbox
   * into it, or turning a team mailbox's sync on), absent where a person
   * agrees to it for their own mailboxes. A text whose words differ by it
   * says both in the revision it names.
   */
  sync: PermissionText
  /** What actions on messages change: agreed to before any is made. */
  actions: PermissionText
  /**
   * What a tool holding a new API key can do: agreed to by creating the key.
   * Takes `write` (the scope acts), `send` (the scope sends) and `team` (the
   * name of the team the key is created in; empty in a personal workspace)
   * props. Unset: this console creates no key (no "Create key" anywhere),
   * as for a server whose keys are made elsewhere by their issuer; listing
   * and revoking the keys it holds stay.
   */
  keyTerms?: AgreementText
  /** What the frame (components/ConsoleShell.vue) calls what it holds. Translated, or a name, which never is. */
  shell: {
    /** The root of the header's breadcrumb, before the section shown, and the lockup's name beside the product's. */
    rootLabel(): string
    /** The accessible name of the sidebar, which holds the sections. */
    navLabel(): string
  }
  /** Sentences of core screens whose words depend on the edition. */
  copy: {
    /** The section with the person's own settings and permissions, as other sentences name it. Read by no screen of the core. */
    accountSection(): string
    /** Under an empty list of mailboxes: what connecting one does. Read by no screen of the core. */
    mailboxesIntro(): string
    /** In a syncing mailbox's sheet: what the index keeps, and where a message's body comes from. Read by no screen of the core. */
    indexHint(): string
    /** In the dialog that turns actions off: what stops. Read by no screen of the core. */
    actionsOff(): string
    /**
     * Beside a write that needs a step-up (giving Read with a grant, a
     * mailbox's key): when the person is asked to prove themselves again.
     * Unset: the core's sentence, which names the password the core's
     * step-up asks for. An edition that sets stepUp words it its own way.
     */
    stepUpHint?(): string
    /**
     * Beside a key that stopped because its creator's account was recovered
     * (stop_reason account_recovered): why, in a sentence. mine: the person
     * reading created it. Unset: the core's sentence, which says only that
     * the account was recovered. An edition whose people recover their
     * account elsewhere names where.
     */
    accountRecovered?(mine: boolean): string
  }
  /**
   * Whether this server's API keys belong to personal workspaces alone, as
   * its key terms say (the server's app.Options.KeysInPersonalWorkspaceOnly,
   * which refuses a team's keys and lets none reach a team's mailbox). Read
   * by no screen of the core.
   */
  personalKeysOnly?: boolean
  /**
   * Whether people make and run teams here (the server's local workspace
   * source): creating a team, inviting into it and administering its
   * members, and accepting a team invitation while signed in. An edition
   * whose workspaces come from elsewhere leaves it out: an invitation link
   * then only ever creates an account. Mailboxes, their grants, their sync
   * and a workspace's API keys are the core's either way.
   */
  teams?: boolean
  /**
   * Whether this server offers pausing one mailbox's sync (the server's
   * app.Options.SyncPauseOffered): an edition sets it only once the sync text
   * its people agree to says what a pause does. A paused mailbox (a recovered
   * one, in any edition) is shown, and its Resume offered, either way. Read by
   * no screen of the core.
   */
  syncPause?: boolean
  /**
   * Whether the edition's account section names the person's role on this
   * server (an owner, who brings people onto it, or a member). An edition
   * whose people have no role on the server leaves it out. Read by no screen
   * of the core.
   */
  serverRole?: boolean
  /**
   * The edition's own sign-in, in place of the core's password card on the
   * signed-out screen (components/SignInView.vue): for people who sign in
   * another way, through a route of the edition's own whose reply is what
   * POST /v1/auth/login answers. It hands that reply to adoptSession
   * (state/session.ts), which stores the session and loads the person as the
   * password sign-in does. The core keeps the frame around it: the brand and
   * the appearance menu above, the notes about a session that ended or a
   * mailbox waiting to finish connecting, and legal.signInFooter below. An
   * invitation link signs nobody up through it. Unset: the core's card.
   *
   * A sign-in that opened or made the person's account key keeps it first
   * (keepAccountKey, state/accountVault.ts), then adopts the session, which
   * begins keyed when this browser holds the key of the person it names; one
   * that never adopts its session settles the key it kept
   * (settleRecord(holder, false)).
   */
  signIn?: Component
  /**
   * The edition's own step-up (docs/key-scheme.md section 11), in place of
   * the core's password dialog (components/StepUpDialog.vue): for people who
   * prove themselves again another way, such as signing in again at their
   * identity provider. state/stepUp.ts calls it when a flow needs a fresh
   * step-up, once for every flow waiting then, with what the first of them
   * asked it for, and the margin it asked for: how many seconds of the ten
   * minutes must still be left (state/session.ts freshStepUp), more for a
   * flow that takes long before the server checks the step-up again (a link
   * at the provider leaves for the provider's page first). It resolves once
   * this session's step-up time is fresh with that margin, which the edition
   * records with steppedUp (state/session.ts) from what its route answered,
   * and the flows go on; it rejects with StepUpCancelled (state/stepUp.ts)
   * when the person gives up, which stops them without a word, and with any
   * other error to stop them with that one. It may be called after awaits,
   * out of the click that started the flow, so a window it opens needs a
   * click of its own; one that sends the whole tab elsewhere instead stops
   * the flows the same way, and a link's return, which waits for the
   * step-up before it is taken, is still in the tab when it comes back.
   * Unset: the password dialog.
   */
  stepUp?: (reason: StepUpReason, margin: number) => Promise<void>
  /**
   * Called once the person has signed out on purpose (from the frame, the
   * account section, or everywhere), after the core has ended the session in
   * this browser and told the server; never when a session expires, is
   * refused, or ends in another tab. An edition may navigate away from here.
   */
  signedOut?: () => void
  /** The line under the wordmark ("by …"), if any. A name, never translated. */
  byline?: string
  /**
   * The edition's own look in the places the frame keeps for it: the
   * sidebar's top and the header (components/ConsoleShell.vue), and the top
   * of the signed-out card (components/SignInView.vue). Each one set is drawn
   * instead of the core's there; unset, the core's. Colours and corners are
   * not set here: they are the tokens of ui/palette.css, which an edition's
   * entry may declare its own way instead of importing that file.
   */
  look?: {
    /**
     * The brand, in place of the core's lockup (components/BrandLockup.vue).
     * Takes `place` (BrandPlace) and `label`: the accessible name the core
     * gives its lockup there, which the brand carries as its own.
     */
    brand?: Component
    /**
     * In place of the core's appearance menu (components/AppearanceMenu.vue):
     * what shows and changes the theme (ui/preferences.ts) and the language
     * (ui/i18n.ts), among the languages offered. One root element, no props.
     */
    appearance?: Component
  }
  /**
   * The languages offered, among the core's (ui/i18n.ts): the only ones a
   * person may choose, and a saved or browser language outside them is passed
   * over for the next, then English. English is always among them, and
   * configureEdition refuses a list without it or with a language the core
   * does not have. Unset: all of the core's. Every catalog still carries the
   * four translations.
   */
  locales?: readonly Locale[]
  /**
   * Where the theme and the language a person chooses are kept, and read back
   * from (ui/preferences.ts, PreferenceStore): before the first frame, whenever
   * the page restores them, and at every choice. Unset: the core's own
   * (hostPreferences), a cookie of this host and local storage. Installed by
   * configureEdition, so before the page chooses either.
   */
  preferences?: PreferenceStore
  /**
   * The edition's own notices to the person, which stay until they dismiss them: drawn by the core's
   * frame (components/ConsoleShell.vue) with the person's notices (components/PersonNotices.vue),
   * right after them, above every section and for as long as the frame is on screen. One root
   * element, or none while there is nothing to say; no props. It reads, words and announces what it
   * shows by itself. Unset: the core's alone.
   */
  notices?: Component
  /**
   * Where passing notices are shown (ui/passing.ts, PassingNotices): every notice the core raises
   * through pass(), and any the edition raises the same way. Unset: the core's own stack, drawn by
   * AppOverlays. Installed by configureEdition before anything renders, as preferences is. Its
   * saidInDialogs names the live regions of the edition's own that a modal dialog may hold to say
   * them: the core says nothing under such a dialog, and never waits for it to close.
   */
  passingNotices?: PassingNotices
  /** Where the edition's legal texts go. Nothing is drawn in a place it leaves empty. */
  legal?: {
    /** Below the sign-up form: what creating the account agrees to. */
    signUp?: Component
    /** At the foot of the sign-in card. */
    signInFooter?: Component
    /** In the form that connects a mailbox, before any access is granted. */
    accountAccess?: Component
  }
  /** Translations beyond the core's, for the edition's own sources. */
  catalogs?: Catalog[]
  /**
   * How long this browser keeps the person's account key (docs/key-scheme.md
   * section 7). Unset: a self-hosted server's rule, wiped at sign-out and
   * whenever the page finds no valid session, since every sign-in opens the
   * password wrap anyway. outlivesExpiry keeps it past a session that merely
   * expires (the hosted service's rule, whose next sign-in then needs no
   * product key): one a page of the console established as expired by the
   * server's clock, at its expiry timer or by a refusal the server's answer
   * dates past expires_at, which marks the record until a session begins
   * with it again. Everything else wipes it: a refusal before the expiry
   * (revoked, ended by a password change, a recovery or a reset, its person
   * disabled), a session given up on unchecked, no session record beside an
   * unmarked key, and sign-out, in every edition (state/session.ts).
   */
  accountKey?: { outlivesExpiry?: boolean }
}

let configured: Edition | null = null

/**
 * Sets the edition. Call before mounting, and before anything renders or asks
 * the server, or chooses the language (initializeLocale). An edition whose
 * languages it refuses (locales) throws, and changes nothing. An edition may
 * set itself again before mounting, once the page knows more (how people sign
 * in, say), after the language was chosen: a language shown that the new one
 * does not offer then gives way as initializeLocale chooses, saving nothing.
 */
export function configureEdition(value: Edition): void {
  // The edition's store first: a language it no longer offers gives way to the one its store keeps.
  const before = setPreferenceStore(value.preferences ?? null)
  const passingBefore = setPassingNotices(value.passingNotices ?? null)
  try { setOfferedLocales(value.locales ?? null) } catch (error) { setPreferenceStore(before); setPassingNotices(passingBefore); throw error }
  configured = value
  if (value.catalogs) addCatalogs(...value.catalogs)
}

/** The configured edition. Without one, a screen would be missing its text: that is a bug, not a state. */
export function edition(): Edition {
  if (!configured) throw new Error('edition: none configured; call configureEdition before mounting')
  return configured
}
