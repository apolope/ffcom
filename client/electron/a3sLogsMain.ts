// Erros do processo principal para o a3s-logs, com as mesmas regras de
// privacidade do renderer (src/lib/a3sLogs.ts). Recebe app e process por
// parâmetro para os testes rodarem no Node, sem o Electron.
import { criarEnvio, descrever, type NomeDoArquivo } from '../src/lib/a3sLogs.ts'

// Valores de render-process-gone que são falha (clean-exit fica de fora).
const MOTIVOS = new Set([
  'abnormal-exit', 'killed', 'crashed', 'oom', 'launch-failed', 'integrity-failure', 'memory-eviction',
])

// Os caminhos do main passam pela pasta do usuário (C:\Users\<nome>\...): sai
// só o que fica dentro do app, e os módulos internos do Node.
export const arquivoDoMain: NomeDoArquivo = (local) => {
  if (/^node:[\w./-]{1,60}$/.test(local)) return local
  const caminho = local.replaceAll('\\', '/')
  const proprio = /\/app\.asar\/dist-electron\/([\w.-]{1,80}\.m?js)$/.exec(caminho)
  if (proprio) return proprio[1]
  return /\/app\.asar\/(node_modules\/[\w@./-]{1,100}\.[cm]?js)$/.exec(caminho)?.[1]
}

interface Ouvinte {
  on(evento: string, ouvinte: (...args: never[]) => void): unknown
}

export interface OpcoesMain {
  token: string | undefined
  versao: string
  // app.isPackaged: desenvolvimento não envia.
  ativo: boolean
  app: Ouvinte
  processo: Ouvinte
  fetch: typeof fetch
}

export function iniciarA3sLogsMain({ token, versao, ativo, app, processo, fetch }: OpcoesMain): void {
  if (!token || !ativo) return
  const envio = criarEnvio({ token, app: 'ffcom-desktop-main', versao, fetch, maximo: 15, esperaMs: 0 })

  function registrar(nivel: 'error' | 'fatal', valor: unknown, tipo: string) {
    try {
      envio.registrar(nivel, descrever(valor, { tipo, arquivo: arquivoDoMain }))
    } catch {
      // O log nunca derruba o main.
    }
  }

  // O Monitor só observa: um ouvinte de 'uncaughtException' tiraria o diálogo
  // de erro que o Electron mostra.
  processo.on('uncaughtExceptionMonitor', (erro: unknown) => registrar('fatal', erro, 'uncaughtException'))
  // No main do Electron, uma rejeição não tratada só vira um aviso no console,
  // e o app segue. Não há monitor para ela, e um ouvinte cala o aviso: ele é
  // repetido aqui.
  processo.on('unhandledRejection', (motivo: unknown) => {
    try {
      console.warn('UnhandledPromiseRejectionWarning:', motivo)
    } catch {
      // Motivo que não se deixa imprimir.
    }
    registrar('error', motivo, 'unhandledRejection')
  })

  app.on('render-process-gone', (_event: unknown, _contents: unknown, detalhes: { reason?: unknown; exitCode?: unknown }) => {
    try {
      const motivo = detalhes?.reason
      if (typeof motivo !== 'string' || !MOTIVOS.has(motivo)) return
      const codigo = Number.isInteger(detalhes.exitCode) ? (detalhes.exitCode as number) : 0
      envio.registrar('error', {
        mensagem: `render-process-gone: ${motivo}`,
        contexto: { tipo: 'render-process-gone', motivo, codigo_de_saida: codigo },
      })
    } catch {
      // Idem.
    }
  })
}
