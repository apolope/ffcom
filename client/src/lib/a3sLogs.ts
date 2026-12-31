// Envio de erros da tela ao a3s-logs, a pilha de logs da A3S (ver
// docs/architecture.md, "Decisão: erros do client no a3s-logs"). Este arquivo
// é a parte comum ao renderer (a3sLogsScreen.ts) e ao main do Electron
// (electron/a3sLogsMain.ts): sem DOM, sem dependência.
//
// Privacidade por lista de permitidos: nenhum texto livre sai daqui.
// error.message, String(reason), argumentos de console e o cabeçalho do stack
// podem trazer nome de pessoa, de canal, de arquivo ou trecho de conversa, e
// o servidor de logs não reconhece isso. Só saem classes e mensagens de
// conjuntos fixos, código, status e quadros de stack reconstruídos.

export const A3S_LOGS_ENDPOINT = 'https://logs-in.a3sitsolutions.com.br/v1/logs'

export type Nivel = 'warn' | 'error' | 'fatal'
export type Contexto = Record<string, string | number | string[]>

const CLASSES = new Set([
  'Error', 'TypeError', 'RangeError', 'ReferenceError', 'SyntaxError', 'URIError', 'EvalError', 'AggregateError',
  // Do próprio client (lib/apiError.ts).
  'ApiError', 'LocalizedError',
  // DOMException.
  'AbortError', 'ConstraintError', 'DataCloneError', 'DataError', 'EncodingError', 'HierarchyRequestError',
  'InvalidAccessError', 'InvalidCharacterError', 'InvalidModificationError', 'InvalidNodeTypeError', 'InvalidStateError',
  'NamespaceError', 'NetworkError', 'NotAllowedError', 'NotFoundError', 'NotReadableError', 'NotSupportedError',
  'OperationError', 'OverconstrainedError', 'QuotaExceededError', 'ReadOnlyError', 'SecurityError', 'TimeoutError',
  'TransactionInactiveError', 'UnknownError', 'VersionError', 'WrongDocumentError',
  // livekit-client e oidc-client-ts.
  'ConnectionError', 'DeviceUnsupportedError', 'NegotiationError', 'PublishDataError', 'PublishTrackError',
  'TrackInvalidError', 'UnexpectedConnectionState', 'UnsupportedServer', 'ErrorResponse', 'ErrorTimeout',
])

// Mensagens dos navegadores e do Node que são constantes. Só o texto exato
// passa; qualquer variação (um nome de propriedade, uma URL) fica de fora.
const MENSAGENS = new Set([
  'Failed to fetch',
  'Load failed',
  'NetworkError when attempting to fetch resource.',
  'Maximum call stack size exceeded',
  'fetch failed',
  'Invalid array length',
  'Invalid string length',
  'Out of memory',
])

const CODIGOS_NODE = new Set([
  'EACCES', 'EADDRINUSE', 'EAGAIN', 'EBUSY', 'ECONNABORTED', 'ECONNREFUSED', 'ECONNRESET', 'EEXIST', 'EHOSTUNREACH',
  'EINVAL', 'EIO', 'EISDIR', 'EMFILE', 'ENETUNREACH', 'ENOENT', 'ENOMEM', 'ENOSPC', 'ENOTDIR', 'ENOTFOUND', 'EPERM',
  'EPIPE', 'EROFS', 'ETIMEDOUT',
  // Conjunto fixo, e não /^ERR_/: o code de um ApiError é texto de servidor.
  'ERR_ABORTED', 'ERR_FAILED', 'ERR_INVALID_ARG_TYPE', 'ERR_INVALID_ARG_VALUE', 'ERR_INVALID_STATE', 'ERR_INVALID_URL',
  'ERR_IPC_CHANNEL_CLOSED', 'ERR_MODULE_NOT_FOUND', 'ERR_OUT_OF_RANGE', 'ERR_STREAM_DESTROYED',
  'ERR_STREAM_PREMATURE_CLOSE', 'ERR_STREAM_WRITE_AFTER_END', 'ERR_UNHANDLED_REJECTION',
])

// Leitura que nunca lança: um getter de erro pode lançar.
export function ler(valor: unknown, chave: string): unknown {
  try {
    return valor === null || valor === undefined ? undefined : (valor as Record<string, unknown>)[chave]
  } catch {
    return undefined
  }
}

// Nome de função ou de componente como o motor escreve: identificadores
// separados por ponto. Texto com espaço, acento ou pontuação não passa.
const NOME = String.raw`(?:new )?[A-Za-z_$<][\w$<>]*(?:\.[A-Za-z_$<][\w$<>]*)*(?: \[as [\w$]+\])?`
const FUNCAO = new RegExp(`^${NOME}$`)
// "at fn (local:1:2)", "at async local:1:2" (V8) e "fn@local:1:2" (Firefox, Safari).
const QUADRO_V8 = /^ {2,}at (?:async )?(?:(.+?) \()?([^()\n]+):(\d{1,7}):(\d{1,7})\)?$/
const QUADRO_GECKO = /^([^@\s]*)@(.+):(\d{1,7}):(\d{1,7})$/
const SO_NOME = new RegExp(String.raw`^ {2,}at (${NOME})(?: \(<anonymous>\))?$`)

// Do endereço do arquivo de um quadro, o que pode sair (ou undefined para
// descartar o quadro): só arquivo do próprio app, sem diretório do usuário.
export type NomeDoArquivo = (local: string) => string | undefined

function quadro(linha: string, arquivo: NomeDoArquivo): string | undefined {
  const m = QUADRO_V8.exec(linha) ?? QUADRO_GECKO.exec(linha)
  if (!m) return undefined
  const [, fn, local, l, c] = m
  const nome = arquivo(local)
  if (!nome) return undefined
  const funcao = fn && fn.length <= 60 && FUNCAO.test(fn) ? fn : ''
  return funcao ? `${funcao} (${nome}:${l}:${c})` : `${nome}:${l}:${c}`
}

// Quadros do stack sem o cabeçalho, que repete a message (e pode ter várias
// linhas imitando quadros). Sem como saber onde o cabeçalho termina, não sai
// quadro nenhum.
export function quadros(erro: unknown, arquivo: NomeDoArquivo, maximo = 8): string[] {
  const stack = ler(erro, 'stack')
  if (typeof stack !== 'string') return []
  const mensagem = ler(erro, 'message')
  let resto = stack.slice(0, 20_000)
  // No formato do Firefox e do Safari não há cabeçalho.
  if (/^ {2,}at /m.test(resto)) {
    const nome = ler(erro, 'name')
    if (typeof mensagem !== 'string' || (typeof nome === 'string' && nome.includes('\n'))) return []
    const inicio = mensagem === '' ? -1 : resto.indexOf(`${mensagem}\n    at `)
    if (inicio >= 0) resto = resto.slice(inicio + mensagem.length + 1)
    else {
      // Sem message, ou montada depois do stack (ApiError, LocalizedError): só
      // vale se o cabeçalho for apenas a classe.
      const [primeira] = resto.split('\n', 1)
      if (!/^[A-Za-z]*(?:Error|Exception)$/.test(primeira)) return []
      resto = resto.slice(primeira.length + 1)
    }
    // Sobrou linha que não é quadro: ainda há texto do cabeçalho.
    if (resto.split('\n').some((linha) => linha !== '' && !linha.startsWith('    at '))) return []
  }
  const saida: string[] = []
  for (const linha of resto.split('\n')) {
    const q = quadro(linha, arquivo)
    if (q) saida.push(q)
    if (saida.length >= maximo) break
  }
  return saida
}

// componentStack do React: só nomes de componentes (código) e posições.
export function quadrosDeComponentes(texto: unknown, arquivo: NomeDoArquivo, maximo = 8): string[] {
  if (typeof texto !== 'string') return []
  const saida: string[] = []
  for (const linha of texto.slice(0, 20_000).split('\n')) {
    const q = SO_NOME.exec(linha)?.[1] ?? quadro(linha, arquivo)
    if (q) saida.push(q.slice(0, 160))
    if (saida.length >= maximo) break
  }
  return saida
}

export interface Descricao {
  mensagem: string
  contexto: Contexto
}

export interface OpcoesDescricao {
  tipo: string
  arquivo: NomeDoArquivo
  // Diz se o código é um dos que o client conhece (o code de um ApiError vem
  // do servidor, que pode ser de terceiros).
  codigoConhecido?: (codigo: string) => boolean
}

export function descrever(valor: unknown, { tipo, arquivo, codigoConhecido }: OpcoesDescricao): Descricao {
  let ehErro = false
  try {
    ehErro = valor instanceof Error || ler(valor, 'constructor') === globalThis.DOMException
  } catch {
    // Proxy que lança no instanceof: trata como valor qualquer.
  }
  const nome = ler(valor, 'name')
  let classe: string
  if (ehErro) classe = typeof nome === 'string' && CLASSES.has(nome) ? nome : 'Outro'
  else classe = valor === null ? 'null' : typeof valor
  const contexto: Contexto = { tipo, classe }

  const codigo = ler(valor, 'code')
  if (typeof codigo === 'string' && codigo.length <= 80) {
    let conhecido = CODIGOS_NODE.has(codigo)
    try {
      conhecido ||= codigoConhecido?.(codigo) === true
    } catch {
      // Sem tradutor, o código fica de fora.
    }
    if (conhecido) contexto.codigo = codigo
  }
  const status = ler(valor, 'status')
  if (typeof status === 'number' && Number.isInteger(status) && status >= 100 && status <= 599) contexto.status = status

  const texto = ehErro ? ler(valor, 'message') : undefined
  let conhecida: string | undefined
  if (typeof texto === 'string') {
    const react = /^Minified React error #(\d{1,4});/.exec(texto)
    if (react) conhecida = `React #${react[1]}`
    else if (MENSAGENS.has(texto)) conhecida = texto
  }

  if (ehErro) {
    const stack = quadros(valor, arquivo)
    if (stack.length) contexto.stack = stack
  }
  const extra = conhecida ?? contexto.codigo ?? contexto.status
  return { mensagem: `${tipo}: ${classe}${extra === undefined ? '' : ` (${extra})`}`, contexto }
}

export interface Evento {
  nivel: Nivel
  mensagem: string
  app: string
  versao?: string
  url?: string
  user_agent?: string
  sessao: string
  contexto: Contexto
  ts: string
}

export interface OpcoesEnvio {
  token: string
  app: 'ffcom-client' | 'ffcom-desktop' | 'ffcom-desktop-main'
  versao?: string
  // Já reduzida a um modelo de rota por quem chama.
  url?: () => string
  userAgent?: string
  fetch: typeof fetch
  beacon?: (url: string, corpo: string) => boolean
  endpoint?: string
  // Teto de eventos enquanto a página (ou o processo) viver.
  maximo?: number
  // Espera antes do primeiro envio, para juntar um lote, e intervalo mínimo
  // entre requisições.
  esperaMs?: number
  intervaloMs?: number
  limiteEnvioMs?: number
}

export interface Envio {
  registrar(nivel: Nivel, descricao: Descricao): void
  // Manda o que está na fila já, sem esperar (fechamento da aba).
  despejar(): void
}

const LOTE = 10
// O servidor trunca o contexto em 2 KiB, o que quebraria o JSON.
const CONTEXTO_MAXIMO = 2000

function encolher(contexto: Contexto): Contexto {
  const copia = { ...contexto }
  for (const chave of ['componentStack', 'stack']) {
    let lista = copia[chave]
    while (Array.isArray(lista) && lista.length && JSON.stringify(copia).length > CONTEXTO_MAXIMO) {
      lista = lista.slice(0, -1)
      copia[chave] = lista
    }
  }
  return copia
}

// Fila com teto e sem repetição: qualquer falha de envio (rede, 401, 413,
// 429, 5xx) descarta o lote. Nada daqui lança, e falha do envio não vira log.
export function criarEnvio(opcoes: OpcoesEnvio): Envio {
  const {
    token, app, versao, url, userAgent, beacon, endpoint = A3S_LOGS_ENDPOINT,
    maximo = 30, esperaMs = 2000, intervaloMs = 10_000, limiteEnvioMs = 8000,
  } = opcoes
  const enviar = opcoes.fetch
  const sessao = Math.random().toString(36).slice(2, 10) + Date.now().toString(36)
  const vistos = new Set<string>()
  let fila: Evento[] = []
  let agendado = false

  function agendar(ms: number) {
    if (agendado) return
    agendado = true
    const timer = setTimeout(() => void lote(), ms)
    ;(timer as unknown as { unref?: () => void }).unref?.()
  }

  async function lote() {
    const eventos = fila.splice(0, LOTE)
    try {
      if (eventos.length) {
        await enviar(endpoint, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'X-A3S-Log-Token': token },
          body: JSON.stringify(eventos),
          signal: AbortSignal.timeout(limiteEnvioMs),
        })
      }
    } catch {
      // Descartado.
    }
    // O intervalo vale a partir da resposta, com ou sem mais fila: um erro
    // logo depois de um lote não dispara outra requisição na hora.
    const timer = setTimeout(() => {
      agendado = false
      if (fila.length) agendar(0)
    }, intervaloMs)
    ;(timer as unknown as { unref?: () => void }).unref?.()
  }

  return {
    registrar(nivel, { mensagem, contexto }) {
      try {
        const primeiro = (lista: unknown) => (Array.isArray(lista) ? lista[0] : '')
        const chave = [mensagem, primeiro(contexto.stack), primeiro(contexto.componentStack), contexto.rota].join('|')
        if (vistos.size >= maximo || vistos.has(chave)) return
        vistos.add(chave)
        fila.push({
          nivel,
          mensagem,
          app,
          versao: versao?.slice(0, 40) || undefined,
          url: url?.(),
          user_agent: userAgent?.slice(0, 256),
          sessao,
          contexto: encolher(contexto),
          ts: new Date().toISOString(),
        })
        agendar(esperaMs)
      } catch {
        // O log nunca derruba quem chamou.
      }
    },
    despejar() {
      try {
        if (!beacon || !fila.length) return
        // sendBeacon não envia cabeçalhos: o token vai na query.
        beacon(`${endpoint}?token=${encodeURIComponent(token)}`, JSON.stringify(fila.splice(0, LOTE)))
      } catch {
        // Descartado.
      }
    },
  }
}
