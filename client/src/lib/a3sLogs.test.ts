// node --test src/lib/a3sLogs.test.ts (npm test). Cobre a privacidade do que
// sai para o a3s-logs, o descarte sem repetição, os tetos e quando o envio
// fica desligado, no renderer e no main do Electron.
import { test, type TestContext } from 'node:test'
import assert from 'node:assert/strict'
import { criarEnvio, descrever, quadros } from './a3sLogs.ts'
import { iniciarA3sLogs, modeloDeRota, type OpcoesTela } from './a3sLogsScreen.ts'
import { arquivoDoMain, iniciarA3sLogsMain } from '../../electron/a3sLogsMain.ts'

const WEB = 'https://app.ffcom.a3sitsolutions.com.br'
const CENTRAL = 'https://central.ffcom.a3sitsolutions.com.br'
const TOKEN = 'token-de-teste'

// Nada disto pode aparecer no corpo enviado.
const PESSOAIS = [
  'Joana', 'Prado', 'joana.prado', 'joana@exemplo.com', 'sala-da-diretoria', 'contrato.pdf', 'te encontro',
  '9f8b7c6d', 'servidor.exemplo.net', 'Users',
]

function semDadoPessoal(corpo: string) {
  for (const p of PESSOAIS) assert.ok(!corpo.toLowerCase().includes(p.toLowerCase()), `vazou "${p}": ${corpo}`)
}

interface Chamada {
  url: string
  init: RequestInit
}

function rede(resposta: (url: string) => Promise<Response> | Response = () => new Response(null, { status: 202 })) {
  const chamadas: Chamada[] = []
  const fetchFalso = (async (url: unknown, init: RequestInit) => {
    chamadas.push({ url: String(url), init })
    return resposta(String(url))
  }) as typeof fetch
  const envios = () => chamadas.filter((c) => c.url.startsWith('https://logs-in.'))
  const corpo = () => envios().map((c) => String(c.init.body)).join('\n')
  const eventos = () => envios().flatMap((c) => JSON.parse(String(c.init.body)) as Record<string, any>[])
  return { fetch: fetchFalso, chamadas, envios, corpo, eventos }
}

type Ouvintes = Record<string, ((e: any) => void)[]>

function janela(fetchFalso: typeof fetch, origem = WEB, caminho = '/') {
  const ouvintes: Ouvintes = {}
  const ouvir = (nome: string, f: (e: any) => void) => void (ouvintes[nome] ??= []).push(f)
  const beacons: { url: string; corpo: Blob }[] = []
  const reportados: unknown[] = []
  const url = new URL(origem)
  const alvo = {
    location: { protocol: url.protocol, host: url.host, pathname: caminho },
    navigator: { userAgent: 'teste', sendBeacon: (u: string, c: Blob) => (beacons.push({ url: u, corpo: c }), true) },
    document: { visibilityState: 'visible', addEventListener: ouvir },
    addEventListener: ouvir,
    fetch: fetchFalso,
    reportError: (e: unknown) => {
      reportados.push(e)
      for (const f of ouvintes.error ?? []) f({ error: e, message: 'x', filename: '', lineno: 0, colno: 0 })
    },
    console: { error: () => {} },
  }
  const disparar = (nome: string, evento: unknown) => (ouvintes[nome] ?? []).forEach((f) => f(evento))
  return { alvo: alvo as unknown as Window & typeof globalThis, disparar, ouvintes, beacons, reportados }
}

function relogio(t: TestContext) {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  return async (ms = 2000) => {
    for (let passou = 0; passou <= ms; passou += 1000) {
      t.mock.timers.tick(1000)
      await new Promise((r) => setImmediate(r))
    }
  }
}

function ligar(j: ReturnType<typeof janela>, extra: Partial<OpcoesTela> = {}) {
  return iniciarA3sLogs(j.alvo, {
    token: TOKEN,
    versao: 'v1.2.3',
    ativo: true,
    centralUrl: CENTRAL,
    codigoConhecido: (c) => c === 'auth.issuer_unavailable',
    ...extra,
  })
}

const erroDeJanela = (error: unknown) => ({ error, message: String(error), filename: '', lineno: 0, colno: 0 })

function errosComDados(): unknown[] {
  const comNome = new Error('falha')
  comNome.name = 'Joana Prado'
  const comCausa = new Error('não abriu contrato.pdf', { cause: new Error('joana@exemplo.com') })
  const multilinha = new TypeError(
    `mensagem de joana.prado: te encontro\n    at Joana_Prado (${WEB}/assets/joana.prado.js:1:1)\nsala-da-diretoria`,
  )
  const nomeMultilinha = new Error('')
  nomeMultilinha.name = `x\n    at Joana (${WEB}/assets/Prado.js:1:1)`
  nomeMultilinha.stack = `${nomeMultilinha.name}\n    at f (${WEB}/assets/index-abc.js:1:1)`
  // message trocada depois de o stack ser montado.
  const trocada = new Error(`Joana\n    at Prado (${WEB}/assets/Joana.js:1:1)`)
  void trocada.stack
  trocada.message = 'outra'
  // message esvaziada, encurtada, sem ser texto ou que lança, com um quadro
  // forjado no cabeçalho.
  const forjada = (mudar: (e: Error) => void) => {
    const e = new Error(`te encontro\n    at Joana (${WEB}/assets/Prado.js:1:1)\nsala-da-diretoria`)
    void e.stack
    mudar(e)
    return e
  }
  const forjadas = [
    forjada((e) => { e.message = '' }),
    forjada((e) => { e.message = 'te encontro' }),
    forjada((e) => { (e as { message: unknown }).message = {} }),
    forjada((e) => { Object.defineProperty(e, 'message', { get: () => { throw new Error('getter') } }) }),
  ]
  const codigoDeServidor = Object.assign(new Error('x'), { name: 'ApiError', code: 'ERR_JOANA_PRADO' })
  const comCodigo = Object.assign(new Error('x'), { code: 'joana.prado', status: '9f8b7c6d' })
  const circular: Record<string, unknown> = { nome: 'Joana Prado', code: 'sala.sala-da-diretoria' }
  circular.eu = circular
  return [
    comNome, comCausa, multilinha, nomeMultilinha, trocada, ...forjadas, codigoDeServidor, comCodigo, circular,
    'te encontro na sala-da-diretoria, Joana',
    { message: 'contrato.pdf', usuario: '9f8b7c6d' },
  ]
}

test('renderer: nada de texto livre no corpo', async (t) => {
  const avancar = relogio(t)
  const r = rede()
  const j = janela(r.fetch, WEB, '/servidores/sala-da-diretoria/9f8b7c6d')
  ligar(j)
  const [primeiro, ...resto] = errosComDados()
  j.disparar('error', erroDeJanela(primeiro))
  for (const reason of resto) j.disparar('unhandledrejection', { reason })
  await avancar(30_000)
  assert.ok(r.eventos().length >= 4)
  semDadoPessoal(r.corpo())
  for (const e of r.eventos()) {
    assert.equal(e.app, 'ffcom-client')
    assert.equal(e.versao, 'v1.2.3')
    assert.equal(e.url, `${WEB}/outra`)
  }
})

test('renderer: classe, código, status e quadros do bundle são preservados', () => {
  const erro = Object.assign(new Error(), { name: 'ApiError', code: 'auth.issuer_unavailable', status: 503 })
  erro.stack = `Error\n    at pedir (${WEB}/assets/index-abc.js:10:20)\n    at ${WEB}/assets/vendor.js:1:2\n    at fora (https://servidor.exemplo.net/x.js:1:1)`
  Object.defineProperty(erro, 'message', { get: () => 'O login está fora do ar' })
  const arquivo = (l: string) => (l.startsWith(`${WEB}/assets/`) ? l.slice(`${WEB}/assets/`.length) : undefined)
  const d = descrever(erro, { tipo: 'unhandledrejection', arquivo, codigoConhecido: () => true })
  assert.equal(d.mensagem, 'unhandledrejection: ApiError (auth.issuer_unavailable)')
  assert.deepEqual(d.contexto, {
    tipo: 'unhandledrejection',
    classe: 'ApiError',
    codigo: 'auth.issuer_unavailable',
    status: 503,
    stack: ['pedir (index-abc.js:10:20)', 'vendor.js:1:2'],
  })
  // Formato do Firefox e do Safari, sem cabeçalho.
  const gecko = { name: 'TypeError', message: 'x is undefined', stack: `abrir@${WEB}/assets/a.js:3:4\n@${WEB}/assets/a.js:5:6` }
  assert.deepEqual(quadros(gecko, arquivo), ['abrir (a.js:3:4)', 'a.js:5:6'])
})

test('renderer: nada lança, nem com getters que lançam', async (t) => {
  const avancar = relogio(t)
  const r = rede()
  const j = janela(r.fetch)
  const raiz = ligar(j)
  const armadilha = {}
  for (const chave of ['name', 'message', 'stack', 'code', 'status']) {
    Object.defineProperty(armadilha, chave, { get: () => { throw new Error('getter') } })
  }
  const revogado = Proxy.revocable({}, {})
  revogado.revoke()
  assert.doesNotThrow(() => {
    j.disparar('error', erroDeJanela(undefined))
    j.disparar('unhandledrejection', { reason: armadilha })
    j.disparar('unhandledrejection', { reason: revogado.proxy })
    raiz.onCaughtError!(armadilha, {})
  })
  await avancar(30_000)
  assert.ok(r.eventos().length >= 1)
})

test('renderer: erro de renderização vai uma vez só, com os componentes', async (t) => {
  const avancar = relogio(t)
  const r = rede()
  const j = janela(r.fetch)
  const raiz = ligar(j)
  const erro = new TypeError('Joana')
  raiz.onUncaughtError!(erro, { componentStack: `\n    at MainPanel (${WEB}/assets/index-D6Y2T37K.js:1:2)\n    at div\n    at App` })
  assert.deepEqual(j.reportados, [erro])
  await avancar(30_000)
  assert.equal(r.eventos().length, 1)
  assert.deepEqual(r.eventos()[0].contexto.componentStack, ['MainPanel (index-D6Y2T37K.js:1:2)', 'div', 'App'])
  semDadoPessoal(r.corpo())
})

test('quadros: message esvaziada ou trocada não deixa passar cabeçalho', () => {
  const tudo = (l: string) => l.split('/').pop()
  const real = `    at f (${WEB}/assets/index-D6Y2T37K.js:1:2)`
  const forjado = `    at Joana (${WEB}/assets/index-D6Y2T37K.js:1:1)`
  const stack = `Error: oi\n${forjado}\nfim\n${real}`
  for (const message of ['', 'oi', 'outra', {}, undefined]) assert.deepEqual(quadros({ name: 'Error', message, stack }, tudo), [])
  assert.deepEqual(quadros({ name: 'Error', message: `oi\n${forjado}\nfim`, stack }, tudo), ['f (index-D6Y2T37K.js:1:2)'])
  // message curta que também aparece no nome da classe.
  assert.deepEqual(quadros({ name: 'Error', message: 'r', stack: `Error: r\n${real}` }, tudo), ['f (index-D6Y2T37K.js:1:2)'])
})

test('renderer: fetch repassa Request e init intactos e devolve a mesma resposta', async () => {
  const resposta = new Response('ok')
  const recebidos: unknown[][] = []
  const j = janela((async (...a: unknown[]) => (recebidos.push(a), resposta)) as typeof fetch)
  ligar(j)
  const pedido = new Request(`${CENTRAL}/api/me`)
  const init = { signal: new AbortController().signal }
  assert.equal(await j.alvo.fetch(pedido, init), resposta)
  assert.equal(recebidos[0][0], pedido)
  assert.equal(recebidos[0][1], init)
})

test('renderer: fetch registra 5xx e falha de rede só nas origens oficiais, por modelo de rota', async (t) => {
  const avancar = relogio(t)
  const r = rede((url) => {
    if (url.startsWith('https://logs-in.')) return new Response(null, { status: 202 })
    if (url.includes('offline')) throw new TypeError('Failed to fetch')
    if (url.includes('cancelado')) throw new DOMException('x', 'AbortError')
    return new Response(null, { status: url.includes('ok') ? 404 : 502 })
  })
  const j = janela(r.fetch)
  ligar(j)
  const f = j.alvo.fetch
  assert.equal((await f(`${CENTRAL}/api/dms/9f8b7c6d/messages?limit=5`)).status, 502)
  assert.equal((await f(`https://channel-test.ffcom.a3sitsolutions.com.br/api/invites/joana`, { method: 'POST' })).status, 502)
  await f(`https://servidor.exemplo.net/api/channels`)
  await f(`${CENTRAL}/api/ok`)
  await assert.rejects(f(`${CENTRAL}/api/accounts/offline`), TypeError)
  await assert.rejects(f(`${CENTRAL}/api/accounts/cancelado`), DOMException)
  await avancar(30_000)
  assert.deepEqual(r.eventos().map((e) => e.mensagem), [
    'fetch 502 GET /api/dms/:id/messages',
    'fetch 502 POST /api/invites/:id',
    'fetch sem resposta GET /api/accounts/:id',
  ])
  semDadoPessoal(r.corpo())
  assert.equal(modeloDeRota('/api/me/e2e-key-backup'), '/api/me/e2e-key-backup')
  assert.equal(modeloDeRota('/api/members/9f8b7c6d/kick'), '/api/members/:id/kick')
  assert.equal(modeloDeRota('/api/avatars/9f8b7c6d'), '/api/avatars/:id')
})

test('falha no envio descarta o lote, sem repetir nem gerar outro log', async (t) => {
  const avancar = relogio(t)
  const falhas: (() => Response)[] = [
    ...[401, 413, 429, 500].map((status) => () => new Response(null, { status })),
    () => {
      throw new TypeError('Failed to fetch')
    },
  ]
  for (const falha of falhas) {
    const r = rede(falha)
    const j = janela(r.fetch)
    ligar(j)
    j.disparar('error', erroDeJanela(new TypeError('a')))
    await avancar(120_000)
    assert.equal(r.envios().length, 1)
    assert.equal(r.eventos().length, 1)
  }
})

test('envio usa token no cabeçalho e tempo limite', async (t) => {
  const avancar = relogio(t)
  const r = rede()
  const j = janela(r.fetch)
  ligar(j)
  j.disparar('error', erroDeJanela(new Error()))
  await avancar()
  const [{ url, init }] = r.envios()
  assert.equal(url, 'https://logs-in.a3sitsolutions.com.br/v1/logs')
  assert.equal((init.headers as Record<string, string>)['X-A3S-Log-Token'], TOKEN)
  assert.ok(init.signal instanceof AbortSignal)
  assert.ok(!String(init.body).includes(TOKEN))
})

test('repetidos vão uma vez, há teto por sessão, lote e intervalo entre requisições', async (t) => {
  const avancar = relogio(t)
  const r = rede()
  const envio = criarEnvio({ token: TOKEN, app: 'ffcom-client', fetch: r.fetch })
  for (let i = 0; i < 500; i++) envio.registrar('error', { mensagem: 'igual', contexto: {} })
  for (let i = 0; i < 500; i++) envio.registrar('error', { mensagem: `erro ${i}`, contexto: {} })
  await avancar(3000)
  assert.equal(r.envios().length, 1)
  await avancar(300_000)
  assert.equal(r.eventos().length, 30)
  assert.equal(r.envios().length, 3)
})

test('fechando a aba, a fila sai por sendBeacon', async () => {
  const r = rede()
  const j = janela(r.fetch)
  ligar(j)
  j.disparar('error', erroDeJanela(new Error()))
  j.disparar('pagehide', {})
  assert.equal(j.beacons.length, 1)
  assert.equal(j.beacons[0].url, `https://logs-in.a3sitsolutions.com.br/v1/logs?token=${TOKEN}`)
  assert.equal(j.beacons[0].corpo.type, 'text/plain')
})

test('desligado sem token, no Android, em desenvolvimento e em outras origens', () => {
  const casos: [string, Partial<OpcoesTela>][] = [
    [WEB, { token: undefined }],
    [WEB, { token: '' }],
    // Android e dev chegam como ativo: false.
    [WEB, { ativo: false }],
    ['http://localhost:5173', {}],
    ['https://ffcom.exemplo.org', {}],
  ]
  for (const [origem, extra] of casos) {
    const r = rede()
    const j = janela(r.fetch, origem)
    assert.deepEqual(ligar(j, extra), {})
    assert.deepEqual(j.ouvintes, {})
    assert.equal(j.alvo.fetch, r.fetch)
  }
  assert.ok(ligar(janela(rede().fetch, 'app://ffcom')).onUncaughtError)
})

function main(r: ReturnType<typeof rede>, extra: { token?: string; ativo?: boolean } = { token: TOKEN, ativo: true }) {
  const ouvintes: Record<string, (...args: any[]) => void> = {}
  const emissor = { on: (nome: string, f: (...args: any[]) => void) => (ouvintes[nome] = f) }
  iniciarA3sLogsMain({
    token: extra.token,
    versao: '1.2.3',
    ativo: extra.ativo ?? true,
    app: emissor,
    processo: emissor,
    fetch: r.fetch,
  })
  return ouvintes
}

test('main: não toca no uncaughtException e não envia texto nem caminho do usuário', async (t) => {
  const avancar = relogio(t)
  const aviso = t.mock.method(console, 'warn', () => {})
  const r = rede()
  const ouvintes = main(r)
  assert.deepEqual(Object.keys(ouvintes).sort(), ['render-process-gone', 'uncaughtExceptionMonitor', 'unhandledRejection'])
  const doDisco = Object.assign(new Error("ENOENT: open 'C:\\Users\\Joana Prado\\contrato.pdf'"), { code: 'ENOENT' })
  doDisco.stack = [
    `Error: ${doDisco.message}`,
    '    at abrir (C:\\Users\\Joana Prado\\AppData\\Local\\Programs\\ffcom\\resources\\app.asar\\dist-electron\\main.js:5:6)',
    '    at file:///C:/Users/joana.prado/ffcom/resources/app.asar/node_modules/electron-updater/out/main.js:1:2',
    '    at x (C:\\Users\\joana.prado\\outro.js:1:1)',
    '    at node:internal/fs/promises:100:3',
  ].join('\n')
  ouvintes.uncaughtExceptionMonitor(doDisco, 'uncaughtException')
  for (const motivo of errosComDados()) ouvintes.unhandledRejection(motivo)
  // O aviso que o Electron daria sem ouvinte continua saindo.
  assert.equal(aviso.mock.callCount(), errosComDados().length)
  ouvintes['render-process-gone']({}, {}, { reason: 'crashed', exitCode: 5 })
  ouvintes['render-process-gone']({}, {}, { reason: 'clean-exit', exitCode: 0 })
  ouvintes['render-process-gone']({}, {}, { reason: 'joana', exitCode: 'Prado' })
  await avancar(120_000)
  semDadoPessoal(r.corpo())
  const eventos = r.eventos()
  assert.equal(eventos[0].nivel, 'fatal')
  assert.equal(eventos[0].app, 'ffcom-desktop-main')
  assert.equal(eventos[0].versao, '1.2.3')
  assert.equal(eventos[0].mensagem, 'uncaughtException: Error (ENOENT)')
  assert.deepEqual(eventos[0].contexto.stack, [
    'abrir (main.js:5:6)',
    'node_modules/electron-updater/out/main.js:1:2',
    'node:internal/fs/promises:100:3',
  ])
  assert.equal(eventos.filter((e) => e.mensagem.startsWith('render-process-gone')).length, 1)
  assert.equal(arquivoDoMain('C:\\Users\\joana\\x.js'), undefined)
})

test('main: teto por processo, descarte na falha e desligado sem token ou fora do pacote', async (t) => {
  const avancar = relogio(t)
  t.mock.method(console, 'warn', () => {})
  const r = rede(() => new Response(null, { status: 429 }))
  const ouvintes = main(r)
  for (let i = 100; i < 600; i++) {
    ouvintes['render-process-gone']({}, {}, { reason: 'oom', exitCode: 1 })
    ouvintes.unhandledRejection(Object.assign(new Error(), { status: i }))
  }
  await avancar(600_000)
  assert.equal(r.eventos().length, 15)
  assert.deepEqual(main(rede(), { token: undefined }), {})
  assert.deepEqual(main(rede(), { token: TOKEN, ativo: false }), {})
})
