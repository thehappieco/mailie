import { afterEach, describe, expect, it, vi } from 'vitest'
import { computed, createSSRApp, h } from 'vue'
import { renderToString, type SSRContext } from 'vue/server-renderer'
import { fileURLToPath } from 'node:url'
import AppearanceMenu from '../src/components/AppearanceMenu.vue'
import { configureEdition, edition, type Edition } from '../src/edition'
import { testEdition } from './edition'
import { addCatalogs, initializeLocale, languageOptions, locale, offeredLanguages, setLocale, supportedLocale, t, type Locale } from '../src/ui/i18n'
import { anyOf, count, since, stamp } from '../src/ui/format'
import { badTranslations, keysOf, managersGivingAccess, repeatedKeys, sourceFiles, usedKeys, type Catalogs } from './i18nGuard'
import { memoryStorage } from './support'

const catalogs: Catalogs = import.meta.glob<Record<string, string[]>>('../src/ui/locales/*.json', { eager: true, import: 'default' })

/** The core's sources: all of src/. An edition has its own catalogs and runs the same guard over its own sources. */
function coreSources(): string[] {
  return sourceFiles(fileURLToPath(new URL('../src', import.meta.url)))
}
afterEach(() => { configureEdition(testEdition); locale.value = 'en'; vi.unstubAllGlobals() })

describe('application languages', () => {
  it('recognizes regional language preferences and rejects unsupported values', () => {
    expect(supportedLocale('pt-BR')).toBe('pt')
    expect(supportedLocale('es-MX')).toBe('es')
    expect(supportedLocale('zh')).toBeUndefined()
    expect(supportedLocale('__proto__')).toBeUndefined()
  })

  it('uses a saved preference, then the browser languages, then English', () => {
    vi.stubGlobal('navigator', { languages: ['fr-CA', 'en'] })
    vi.stubGlobal('document', { cookie: 'mailie_locale=de', documentElement: { lang: '' } })
    initializeLocale()
    expect(locale.value).toBe('de')
    expect(document.documentElement.lang).toBe('de')
    vi.stubGlobal('document', { cookie: '', documentElement: { lang: '' } })
    vi.stubGlobal('localStorage', { getItem() { throw new Error('disabled') }, setItem() { throw new Error('disabled') } })
    initializeLocale()
    expect(locale.value).toBe('fr')
    vi.stubGlobal('navigator', { languages: ['zh-CN', 'ja'] })
    initializeLocale()
    expect(locale.value).toBe('en')
    vi.stubGlobal('navigator', { languages: ['pt-BR'] })
    initializeLocale()
    expect(document.documentElement.lang).toBe('pt-BR')
    setLocale('es')
    expect(locale.value).toBe('es')
  })

  it('reactively changes labels and locale-specific dates and numbers', () => {
    const label = computed(() => t('Workspace'))
    const number = computed(() => count(1234))
    expect(label.value).toBe('Workspace')
    expect(number.value).toBe('1,234')
    locale.value = 'pt'
    expect(label.value).toBe('Espaço de trabalho')
    expect(number.value).toBe('1.234')
    locale.value = 'de'
    expect(label.value).toBe('Arbeitsbereich')
    expect(stamp(Date.UTC(2026, 8, 8, 12) / 1000)).toContain('2026')
    expect(since(Math.floor(Date.now() / 1000) - 180)).toContain('3')
  })

  it('joins alternatives with the page language’s own “or”', () => {
    expect(anyOf(['Read', 'Act', 'Send'])).toBe('Read, Act, or Send')
    expect(anyOf(['Act'])).toBe('Act')
    locale.value = 'pt'
    expect(anyOf(['Leitura', 'Ações', 'Envio'])).toBe('Leitura, Ações ou Envio')
    locale.value = 'de'
    expect(anyOf(['Lesen', 'Senden'])).toBe('Lesen oder Senden')
  })

  it('interpolates values as plain text and leaves unknown text alone', () => {
    locale.value = 'pt'
    const value = '<img src=x onerror=alert(1)>'
    expect(t('{email} was removed from Mailie.', { email: value })).toBe(`${value} foi removida do Mailie.`)
    expect(t('A string nobody translated')).toBe('A string nobody translated')
  })

  it('tells apart the same English with a context the screen never shows', () => {
    // A key is Active|key, an account Active: French says the two differently.
    expect(t('Active|key')).toBe('Active')
    expect(t('Active')).toBe('Active')
    locale.value = 'fr'
    expect(t('Active|key')).toBe('Active')
    expect(t('Active')).toBe('Actif')
    expect(t('Nobody translated this|context')).toBe('Nobody translated this')
  })

  it('provides all four translations and exactly preserves every interpolation placeholder', () => {
    expect(badTranslations(catalogs)).toEqual([])
  })

  it('defines every key in exactly one catalog', () => {
    expect(repeatedKeys(catalogs)).toEqual([])
  })

  it('translates every literal key the core uses, and keeps no unused one', () => {
    const used = usedKeys(coreSources())
    const all = keysOf(catalogs)
    expect([...used].filter(key => !all.has(key))).toEqual([])
    expect([...all].filter(key => !used.has(key))).toEqual([])
  })

  it('has each provider’s whole sentences in every locale, never a name filled into a template', () => {
    const entries = Object.assign({}, ...Object.values(catalogs)) as Record<string, string[]>
    const sentences: Record<string, string[]> = {
      'Continue to Google': ['Continuar no Google', 'Continuar en Google', 'Continuer vers Google', 'Weiter zu Google'],
      'Continue to Microsoft': ['Continuar na Microsoft', 'Continuar en Microsoft', 'Continuer vers Microsoft', 'Weiter zu Microsoft'],
      'Opening Google…': ['Abrindo o Google…', 'Abriendo Google…', 'Ouverture de Google…', 'Google wird geöffnet…'],
      'Opening Microsoft…': ['Abrindo a Microsoft…', 'Abriendo Microsoft…', 'Ouverture de Microsoft…', 'Microsoft wird geöffnet…'],
      'Add a Google account': ['Adicionar conta Google', 'Añadir una cuenta de Google', 'Ajouter un compte Google', 'Google-Konto hinzufügen'],
      'Add a Microsoft account': ['Adicionar conta Microsoft', 'Añadir una cuenta de Microsoft', 'Ajouter un compte Microsoft', 'Microsoft-Konto hinzufügen'],
      'Add an iCloud account': ['Adicionar conta iCloud', 'Añadir una cuenta de iCloud', 'Ajouter un compte iCloud', 'iCloud-Konto hinzufügen'],
      'Other server (IMAP)': ['Outro servidor (IMAP)', 'Otro servidor (IMAP)', 'Autre serveur (IMAP)', 'Anderer Server (IMAP)'],
    }
    for (const [source, translations] of Object.entries(sentences)) expect(entries[source], source).toEqual(translations)
    expect(Object.keys(entries).filter(key => /^(Continue to|Opening) \{provider\}/.test(key))).toEqual([])
  })

  it('says a mailbox’s first sync finished without its address, in every language: a passing notice carries none', () => {
    const entries = Object.assign({}, ...Object.values(catalogs)) as Record<string, string[]>
    expect(entries['A mailbox finished its first sync.']).toEqual([
      'Uma caixa de email terminou a primeira sincronização.',
      'Un buzón terminó su primera sincronización.',
      'Une boîte mail a terminé sa première synchronisation.',
      'Ein Postfach hat die erste Synchronisierung abgeschlossen.',
    ])
    expect(entries['{email} finished its first sync.']).toBeUndefined()
  })

  it('says the person’s sync turned off of their personal mailboxes alone, in every language: a team’s sync is its workspace’s', () => {
    const entries = Object.assign({}, ...Object.values(catalogs)) as Record<string, string[]>
    expect(entries['Sync of your personal mailboxes is off; their index is deleted.']).toEqual([
      'A sincronização das suas caixas de email pessoais está desligada; o índice delas foi apagado.',
      'La sincronización de tus buzones personales está desactivada; su índice se eliminó.',
      'La synchronisation de vos boîtes mail personnelles est désactivée ; leur index est supprimé.',
      'Die Synchronisierung Ihrer persönlichen Postfächer ist aus; ihr Index ist gelöscht.',
    ])
    expect(entries['Sync is off. Mailie deleted the index of your mail.']).toBeUndefined()
    expect(entries['Sync of your personal mailboxes is off, and what Mailie indexed of them is deleted.']).toBeUndefined()
  })

  it('never says that managing a mailbox is enough to give access to it', () => {
    expect(managersGivingAccess({ old: { 'Whoever manages it can give you access.': [], 'Joining gives no access until someone who manages one gives it.': [] } })).toHaveLength(2)
    expect(managersGivingAccess(catalogs)).toEqual([])
  })

  it('names a mailbox with each language’s own word in what a link at the provider says', () => {
    // The words every other text uses: a link names no new one.
    const words = ['caixa de email', 'buzón', 'boîte mail', 'Postfach']
    const said = [
      'Enter the mailbox’s address instead',
      'For a shared mailbox, or when Microsoft says your organization’s administrator must approve Mailie.',
      'Access was not allowed, so nothing was connected. If Microsoft said your organization’s administrator must approve Mailie, ask them, or enter the mailbox’s address instead.',
      'Microsoft’s mail server did not accept this account, so nothing was connected. Check that it has an Outlook or Exchange mailbox with IMAP turned on, or enter the mailbox’s address instead.',
      'Microsoft did not give Mailie a usable address for this account, so nothing was connected. Enter the mailbox’s address instead.',
      'Mailie needs to confirm it is you to finish connecting the mailbox. Start again.',
    ]
    const entries = Object.assign({}, ...Object.values(catalogs)) as Record<string, string[]>
    for (const source of said) {
      expect(entries[source], source).toHaveLength(4)
      entries[source]!.forEach((translation, index) => expect(translation, `${source} (${index})`).toContain(words[index]))
    }
  })

  it('lets an edition add translations without changing the core’s', () => {
    locale.value = 'pt'
    addCatalogs({ 'A sentence only an edition says': ['Uma frase que só uma edição diz', 'x', 'x', 'x'], 'Workspace': ['Outra coisa', 'x', 'x', 'x'] })
    expect(t('A sentence only an edition says')).toBe('Uma frase que só uma edição diz')
    expect(t('Workspace')).toBe('Espaço de trabalho')
  })
})

describe('the languages an edition offers', () => {
  const three: Edition = { ...testEdition, locales: ['pt', 'en', 'es'] }

  /** The language menu's options, as the appearance dialog lists them. */
  async function menuOptions(): Promise<string[]> {
    const context: SSRContext = {}
    const html = await renderToString(createSSRApp({ render: () => h(AppearanceMenu) }), context)
    return [...(html + Object.values(context.teleports ?? {}).join('')).matchAll(/<option value="(\w+)"/g)].map(match => match[1]!)
  }

  /** A page whose preferences are kept in memory: what setLocale writes, and nothing else, lands here. */
  function stubPreferences(cookie = '') {
    const storage = memoryStorage()
    const page = { cookie, documentElement: { lang: '' } }
    vi.stubGlobal('localStorage', storage)
    vi.stubGlobal('document', page)
    vi.stubGlobal('location', new URL('https://mail.example.org/'))
    return { storage, page }
  }

  it('are all of the core’s when the edition names none, in the core’s order', async () => {
    expect(offeredLanguages()).toEqual(languageOptions)
    expect(offeredLanguages().map(option => option.value)).toEqual(['pt', 'en', 'es', 'fr', 'de'])
    expect(await menuOptions()).toEqual(['pt', 'en', 'es', 'fr', 'de'])
  })

  it('are only the edition’s, in the core’s order, in the menu and in what a preference or a browser may name', async () => {
    configureEdition({ ...testEdition, locales: ['es', 'en', 'pt'] })
    expect(offeredLanguages().map(option => option.value)).toEqual(['pt', 'en', 'es'])
    expect(await menuOptions()).toEqual(['pt', 'en', 'es'])
    expect(supportedLocale('es-MX')).toBe('es')
    expect(supportedLocale('fr')).toBeUndefined()
    expect(supportedLocale('de-DE')).toBeUndefined()
    // The page still carries the French and German translations: an edition only narrows what is offered.
    locale.value = 'fr'
    expect(t('Workspace')).toBe('Espace de travail')
    locale.value = 'de'
    expect(t('Workspace')).toBe('Arbeitsbereich')
  })

  it('move a page already showing one the edition, set again, no longer offers to the next, saving nothing', () => {
    const { storage, page } = stubPreferences('mailie_locale=fr')
    vi.stubGlobal('navigator', { languages: ['de-DE', 'es'] })
    initializeLocale()
    expect(locale.value).toBe('fr')
    configureEdition(three)
    expect(locale.value).toBe('es')
    expect(page.documentElement.lang).toBe('es')
    expect(storage.length).toBe(0)
    expect(page.cookie).toBe('mailie_locale=fr')
    // One still offered stays, whichever edition comes next.
    setLocale('pt')
    for (const next of [three, { ...three, byline: 'again' }, testEdition]) {
      configureEdition(next)
      expect(locale.value).toBe('pt')
    }
  })

  it('pass over a saved language the edition does not offer for the browser’s, then English', () => {
    configureEdition(three)
    stubPreferences('mailie_locale=fr')
    vi.stubGlobal('navigator', { languages: ['de-DE', 'es'] })
    initializeLocale()
    expect(locale.value).toBe('es')
    expect(document.documentElement.lang).toBe('es')
    vi.stubGlobal('navigator', { languages: ['de-DE', 'fr-CA'] })
    initializeLocale()
    expect(locale.value).toBe('en')
    // An offered one saved is kept, as before.
    stubPreferences('mailie_locale=pt')
    initializeLocale()
    expect(locale.value).toBe('pt')
  })

  it('are the only ones a person may choose: another changes and saves nothing', () => {
    configureEdition(three)
    const { storage, page } = stubPreferences()
    locale.value = 'pt'
    for (const refused of ['de', 'fr', 'pt-BR', '__proto__'] as Locale[]) {
      setLocale(refused)
      expect(locale.value).toBe('pt')
      expect(storage.length).toBe(0)
      expect(page.cookie).toBe('')
      expect(page.documentElement.lang).toBe('')
    }
    setLocale('es')
    expect(locale.value).toBe('es')
    expect(storage.getItem('mailie_locale')).toBe('es')
    expect(page.cookie).toMatch(/^mailie_locale=es;/)
  })

  it('always include English, among the core’s languages: any other list is refused, and the edition before stays', () => {
    configureEdition(three)
    for (const locales of [['pt', 'es'], [], ['en', 'it'], ['en', 'pt-BR']] as Locale[][]) {
      expect(() => configureEdition({ ...testEdition, byline: 'refused', locales })).toThrow(locales.includes('en') ? /not among the core's languages/ : /must include 'en'/)
      expect(edition()).toBe(three)
      expect(offeredLanguages().map(option => option.value)).toEqual(['pt', 'en', 'es'])
    }
    configureEdition(testEdition)
    expect(offeredLanguages()).toHaveLength(5)
  })
})
