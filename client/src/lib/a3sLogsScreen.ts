// Captura dos erros da tela (web, PWA e renderer do desktop) para o a3s-logs
// (ver a3sLogs.ts e docs/architecture.md, "Decisão: erros do client no
// a3s-logs"). O que o código trata e só manda para o console não é enviado.
import { criarEnvio, descrever, quadrosDeComponentes, type Descricao, type Envio, type NomeDoArquivo } from './a3sLogs.ts'

// Só as origens publicadas enviam (são as que o CORS do endpoint aceita):
// desenvolvimento, preview e cópias de terceiros ficam de fora.
const APPS = {
  'https://app.ffcom.a3sitsolutions.com.br': 'ffcom-client',
  'app://ffcom': 'ffcom-desktop',
} as const

// Servidor de comunidade oficial de teste. Os de terceiros não são
// observados: o endereço deles não pode sair daqui.
const CHANNEL_OFICIAL = 'https://channel-test.ffcom.a3sitsolutions.com.br'

const PAGINAS = new Set(['/', '/index.html', '/auth/callback', '/auth/desktop', '/auth/android', '/convite'])

// Trechos fixos das rotas das APIs; o resto é id, código de convite etc.
const TRECHOS = new Set([
  'api', 'accept', 'accounts', 'attachments', 'avatar', 'avatars', 'ban', 'bans', 'categories', 'channels', 'devices', 'display-name', 'dms',
  'e2e-key-backup', 'friends', 'grants', 'invites', 'join', 'kick', 'lookup', 'me', 'members', 'messages', 'move',
  'mutes', 'order',
  'overwrites', 'participants', 'presence', 'profile-name', 'push', 'push-grant', 'redeem', 'requests', 'roles', 'servers', 'status',
  'threads', 'token', 'voice', 'ws',
])
const METODOS = new Set(['GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS'])

export function modeloDeRota(caminho: string): string {
  return caminho
    .split('/')
    .slice(0, 10)
    .map((t) => (t === '' || TRECHOS.has(t) ? t : ':id'))
    .join('/')
}

export interface OpcoesTela {
  token: string | undefined
  versao?: string
  // false no app Android, que não envia nada.
  ativo: boolean
  // VITE_SERVER_CENTRAL_URL: as falhas de fetch para ele são registradas.
  centralUrl?: string
  codigoConhecido?: (codigo: string) => boolean
}

interface OpcoesDaRaiz {
  onUncaughtError?: (erro: unknown, info: { componentStack?: string }) => void
  onCaughtError?: (erro: unknown, info: { componentStack?: string }) => void
}

// Recebe a janela como parâmetro para os testes rodarem no Node. Devolve as
// opções do createRoot; com o envio desligado, nenhuma, e o React mantém o
// comportamento padrão.
export function iniciarA3sLogs(janela: Window & typeof globalThis, opcoes: OpcoesTela): OpcoesDaRaiz {
  try {
    return iniciar(janela, opcoes)
  } catch {
    return {}
  }
}

function iniciar(janela: Window & typeof globalThis, opcoes: OpcoesTela): OpcoesDaRaiz {
  const { token, versao, ativo, centralUrl, codigoConhecido } = opcoes
  const { protocol, host } = janela.location
  const origem = `${protocol}//${host}`
  const app = APPS[origem as keyof typeof APPS]
  if (!token || !ativo || !app) return {}

  const buscar = janela.fetch.bind(janela)
  const envio: Envio = criarEnvio({
    token,
    app,
    versao,
    fetch: buscar,
    userAgent: janela.navigator.userAgent,
    url: () => {
      const { pathname } = janela.location
      return origem + (PAGINAS.has(pathname) ? pathname : '/outra')
    },
    beacon: (url, corpo) => janela.navigator.sendBeacon(url, new Blob([corpo], { type: 'text/plain' })),
  })

  // Só os arquivos do bundle, com o hash que o Vite põe no nome.
  const arquivo: NomeDoArquivo = (local) => {
    if (!local.startsWith(`${origem}/`)) return undefined
    return /^\/assets\/([\w.-]{1,70}-[\w-]{8}\.js)$/.exec(local.slice(origem.length))?.[1]
  }
  const descricao = (valor: unknown, tipo: string): Descricao =>
    descrever(valor, { tipo, arquivo, codigoConhecido })

  // Erros já registrados pelo createRoot, que o reportError repete em 'error'.
  const registrados = new WeakSet<object>()

  function seguro(f: () => void) {
    try {
      f()
    } catch {
      // O log nunca derruba a tela.
    }
  }

  janela.addEventListener('error', (e) =>
    seguro(() => {
      const erro: unknown = e.error
      if (typeof erro === 'object' && erro !== null && registrados.has(erro)) return
      // Aviso do navegador, sem consequência e muito repetido.
      if (typeof e.message === 'string' && e.message.startsWith('ResizeObserver loop')) return
      const d = descricao(erro, 'window.onerror')
      // Sem objeto de erro (script de outra origem), só a posição no bundle.
      const nome = arquivo(e.filename)
      if (!d.contexto.stack && nome) d.contexto.stack = [`${nome}:${e.lineno}:${e.colno}`]
      envio.registrar('error', d)
    }),
  )
  janela.addEventListener('unhandledrejection', (e) =>
    seguro(() => envio.registrar('error', descricao(e.reason, 'unhandledrejection'))),
  )
  janela.addEventListener('pagehide', () => envio.despejar())
  janela.document.addEventListener('visibilitychange', () => {
    if (janela.document.visibilityState === 'hidden') envio.despejar()
  })

  const observadas = new Set([CHANNEL_OFICIAL])
  seguro(() => {
    if (centralUrl) observadas.add(new URL(centralUrl).origin)
  })
  janela.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    let alvo: { rota: string; metodo: string } | undefined
    seguro(() => {
      const pedido = typeof input === 'string' || input instanceof URL ? undefined : input
      const url = new URL(pedido ? pedido.url : String(input), origem)
      if (!observadas.has(url.origin)) return
      const metodo = String(init?.method ?? pedido?.method ?? 'GET').toUpperCase()
      alvo = { rota: modeloDeRota(url.pathname), metodo: METODOS.has(metodo) ? metodo : 'outro' }
    })
    const falha = (classe: string, status?: number) =>
      seguro(() => {
        if (!alvo) return
        envio.registrar('error', {
          mensagem: `fetch ${status ?? 'sem resposta'} ${alvo.metodo} ${alvo.rota}`,
          contexto: { tipo: 'fetch', classe, ...alvo, ...(status === undefined ? {} : { status }) },
        })
      })
    try {
      const resposta = await buscar(input, init)
      if (resposta.status >= 500) falha('http', resposta.status)
      return resposta
    } catch (erro) {
      // TypeError é a falha de rede; cancelamento (AbortError) não conta.
      if (erro instanceof TypeError) falha('TypeError')
      throw erro
    }
  }

  function doReact(erro: unknown, info: { componentStack?: string }, tipo: string) {
    seguro(() => {
      const d = descricao(erro, tipo)
      const componentes = quadrosDeComponentes(info?.componentStack, arquivo)
      if (componentes.length) d.contexto.componentStack = componentes
      envio.registrar('error', d)
      if (typeof erro === 'object' && erro !== null) registrados.add(erro)
    })
  }

  return {
    // reportError e console.error são o que o React faz sem estas opções.
    onUncaughtError: (erro, info) => {
      doReact(erro, info, 'react')
      janela.reportError(erro)
    },
    onCaughtError: (erro, info) => {
      doReact(erro, info, 'react-capturado')
      janela.console.error(erro)
    },
  }
}
