import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import './index.css'
import { Root } from './Root'
import { AuthProvider } from './auth/AuthProvider'
import i18n, { initI18n } from './i18n'
import { iniciarA3sLogs } from './lib/a3sLogsScreen'
import { setupAndroidBackButton } from './lib/androidBackButton'
import { captureInviteFromLocation, setupAndroidInviteLinks } from './lib/pendingInvite'
import { isAndroidApp } from './lib/platform'
import { installScrollbarActivity } from './lib/scrollbarActivity'

// Primeiro, para pegar também os erros da inicialização. Sem o token no
// build, em desenvolvimento e no app Android, não faz nada.
const opcoesDaRaiz = iniciarA3sLogs(window, {
  token: import.meta.env.VITE_A3S_LOG_TOKEN,
  versao: import.meta.env.VITE_APP_VERSION,
  ativo: import.meta.env.PROD && !isAndroidApp(),
  centralUrl: import.meta.env.VITE_SERVER_CENTRAL_URL,
  // O code vem do servidor, que pode ser de terceiros: só sai se for um dos
  // que têm texto em locales/.
  codigoConhecido: (codigo) => /^[a-z0-9_]+(\.[a-z0-9_]+)+$/.test(codigo) && i18n.exists(`errors.${codigo}`),
})

// Antes do render: a primeira tela já sai no idioma escolhido.
initI18n()
installScrollbarActivity()
void setupAndroidBackButton()
// Rota /convite (web) e App Link /convite (Android), antes do login e do
// primeiro render. Ver lib/pendingInvite.ts.
captureInviteFromLocation()
void setupAndroidInviteLinks()

createRoot(document.getElementById('root')!, opcoesDaRaiz).render(
  <StrictMode>
    <AuthProvider>
      <Root />
    </AuthProvider>
  </StrictMode>,
)
