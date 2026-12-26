// An edition's own notices to the person (Edition.notices), on a page
// (test/dom.ts): drawn by the core's frame with the person's notices, above
// every section, whichever section is shown, and nothing where an edition has
// none. What they say, and when, is each edition's own specs'.
import './dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, onBeforeUnmount, onMounted, ref } from 'vue'
import { click, find, flush, page, words } from './dom'
import { mount, type Mounted } from './mount'
import type { PersonNotice } from '../src/api/types'
import ConsoleShell from '../src/components/ConsoleShell.vue'
import { configureEdition, type Edition } from '../src/edition'
import { testEdition, testSections } from './edition'
import { adoptSession, signOut } from '../src/state/session'
import { announce, announcement } from '../src/ui/announce'
import { failure, json, reply, serve, stubPage } from './support'

/** What the server holds for the person: someone removed a mailbox they read. */
const removed: PersonNotice = {
  id: 'ntc_1', kind: 'removed', workspace_id: 'wsp_000000000000bbbb', workspace_name: 'Support', account_id: 'acc_000000000000aaaa',
  mailbox: 'support@example.test', at: 1_790_000_000, state: 'removed', recoverable_until: 1_792_592_000,
}

let mounted: Mounted | null = null
/** How many times the edition's notices came on screen, and left it. */
let came = 0
let left = 0
const saying = ref('')

/** An edition's notices: a list while there is something to say, else nothing. */
const Notices = defineComponent({
  name: 'EditionNotices',
  setup() {
    onMounted(() => came++)
    onBeforeUnmount(() => left++)
    return () => saying.value ? h('ul', { class: 'edition-notices' }, [h('li', saying.value)]) : null
  },
})

beforeEach(() => {
  stubPage()
  came = left = 0
  saying.value = 'The edition says something.'
  serve(({ path }) => {
    switch (path) {
      case '/v1/auth/logout': return new Response(null, { status: 204 })
      case '/v1/me/notices': return json([removed])
      case '/v1/accounts':
      case '/v1/providers': return json([])
      case '/v1/me/sync-consent':
      case '/v1/me/actions-consent': return json({ consented: false, current_version: 'v1' })
    }
    return failure('not_found', 404)
  })
})
afterEach(async () => {
  mounted?.unmount()
  mounted = null
  await signOut().catch(() => {})
  configureEdition(testEdition)
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

/** The core's frame around the test sections, under the test edition with these changes. */
async function drawn(changes: Partial<Edition>) {
  configureEdition({ ...testEdition, ...changes })
  await adoptSession(reply())
  mounted = mount(ConsoleShell, { sections: testSections, home: 'mailboxes', account: 'account' })
  await vi.waitFor(() => expect(find('.person-notices')).not.toBeNull())
  await flush()
}

/** What the frame's content holds from top to bottom, told by the classes the core and these specs give it. */
const order = () => page.querySelectorAll('.console-content .console-section-intro, .console-content .person-notices, .console-content .edition-notices, .console-content .test-section')
  .map(element => element.className)

describe('an edition’s own notices', () => {
  it('are drawn after the person’s, above every section', async () => {
    await drawn({ notices: Notices })
    expect(order()).toEqual(['console-section-intro', 'person-notices', 'edition-notices', 'test-section'])
    expect(words(find('.edition-notices')!)).toBe('The edition says something.')
    // Of the content area itself, so they keep the room it puts between what it shows (ui/surface.css).
    expect(find('.edition-notices')!.parentNode).toBe(find('#console-content'))
  })

  it('stay as the person goes from one section to another, and leave with the frame', async () => {
    await drawn({ notices: Notices })
    await click(find('.console-sidebar .profile-trigger'))
    expect(words(find('.console-header h1')!)).toBe('Account')
    expect(order()).toEqual(['console-section-intro', 'person-notices', 'edition-notices', 'test-section', 'test-section'])
    // The same ones: they are not read, nor said, again at every section.
    expect([came, left]).toEqual([1, 0])
    mounted!.unmount()
    mounted = null
    expect(left).toBe(1)
  })

  it('come and go with what the edition has to say, the person’s own staying as they are', async () => {
    saying.value = ''
    await drawn({ notices: Notices })
    expect(came).toBe(1)
    expect(order()).toEqual(['console-section-intro', 'person-notices', 'test-section'])
    saying.value = 'Something new.'
    await flush()
    expect(order()).toEqual(['console-section-intro', 'person-notices', 'edition-notices', 'test-section'])
    saying.value = ''
    await flush()
    expect(order()).toEqual(['console-section-intro', 'person-notices', 'test-section'])
  })

  it('are said beside the person’s, which are read as the page opens too: neither takes the other’s place', async () => {
    const Saying = defineComponent({
      name: 'SayingNotices',
      setup() {
        onMounted(() => announce('The edition says something.', { beside: true }))
        return () => null
      },
    })
    await drawn({ notices: Saying })
    expect(announcement.value).toBe(`The edition says something. ${words(find('.person-notice-text')!)}`)
  })

  it('are nothing where an edition has none: the person’s alone, and the sections', async () => {
    await drawn({})
    expect(order()).toEqual(['console-section-intro', 'person-notices', 'test-section'])
    expect(came).toBe(0)
  })
})
