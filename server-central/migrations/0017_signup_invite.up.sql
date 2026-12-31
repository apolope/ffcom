-- Cadastro por convite (SIGNUP_MODE=invite). Em vez de criar o usuário pela
-- API, a aprovação cria um convite no Authentik;
-- a pessoa define a senha pelo link do e-mail que o
-- próprio Authentik manda, e o flow cria a conta já em ffcom-users. O
-- server-central acompanha o convite pelo notificador até a conta aparecer.
-- Ver docs/architecture.md, "Decisão: cadastro com aprovação pelo Telegram",
-- "Modo convite".
--
-- status novos:
--   invited  convite criado no Authentik, esperando a pessoa definir a
--            senha; vira approved quando aparece a conta com o atributo
--            ffcom_signup_request deste pedido
--   expired  o convite venceu sem a conta ser criada; dá para reenviar
--
-- invitation_uuid         pk do convite no Authentik (é o token do link: não
--                         vai para log nem para o Telegram)
-- invitation_expires_at   validade do convite; gravada antes de pedi-lo ao
--                         Authentik, então preenchida sem invitation_uuid
--                         quer dizer convite pedido cuja resposta se perdeu
-- invitation_watch_until  até quando a conta ainda pode aparecer por um link
--                         que já tinha sido aberto quando o convite foi
--                         apagado (reprovar, cancelar, reenviar)
-- invitation_alerted_at   quando o Telegram foi avisado de que essa conta
--                         apareceu depois da decisão (um aviso só)
-- invitation_checked_at   última conferência pelo notificador, que começa
--                         pelos conferidos há mais tempo
ALTER TABLE signup_requests
    DROP CONSTRAINT signup_requests_status_check,
    ADD CONSTRAINT signup_requests_status_check
        CHECK (status IN ('pending', 'approving', 'invited', 'expired', 'approved', 'rejected')),
    ADD COLUMN invitation_uuid UUID,
    ADD COLUMN invitation_expires_at TIMESTAMPTZ,
    ADD COLUMN invitation_watch_until TIMESTAMPTZ,
    ADD COLUMN invitation_alerted_at TIMESTAMPTZ,
    ADD COLUMN invitation_checked_at TIMESTAMPTZ;

-- Pedido convidado (ou com convite vencido, que ainda pode ser reenviado)
-- continua em aberto: um por e-mail e por nome de usuário.
DROP INDEX signup_requests_open_email;
DROP INDEX signup_requests_open_username;
CREATE UNIQUE INDEX signup_requests_open_email ON signup_requests (email)
    WHERE status IN ('pending', 'approving', 'invited', 'expired');
CREATE UNIQUE INDEX signup_requests_open_username ON signup_requests (username)
    WHERE status IN ('pending', 'approving', 'invited', 'expired');
