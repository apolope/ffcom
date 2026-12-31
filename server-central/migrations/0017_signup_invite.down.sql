-- Aplicada à mão, com o server-central parado: a imagem anterior não sobe com
-- a 0017 registrada. O passo a passo está em docs/architecture.md, "Modo
-- convite", "Volta de imagem".
--
-- Convidados e vencidos voltam a pendente, para alguém decidir de novo no
-- modo legacy, e também os pedidos em decisão ou com convite de resposta
-- perdida. O convite que ainda existir no Authentik precisa ser apagado à
-- mão (nome ffcom-signup-<id do pedido>).
UPDATE signup_requests
SET status = 'pending', decided_by = NULL, decided_at = NULL, updated_at = now(),
    failure = 'convite desfeito pela migration 0017 down; apague o convite no Authentik antes de aprovar'
WHERE status IN ('invited', 'expired')
   OR (status IN ('pending', 'approving') AND (invitation_uuid IS NOT NULL OR invitation_expires_at IS NOT NULL));

DROP INDEX signup_requests_open_email;
DROP INDEX signup_requests_open_username;
CREATE UNIQUE INDEX signup_requests_open_email ON signup_requests (email)
    WHERE status IN ('pending', 'approving');
CREATE UNIQUE INDEX signup_requests_open_username ON signup_requests (username)
    WHERE status IN ('pending', 'approving');

ALTER TABLE signup_requests
    DROP COLUMN invitation_checked_at,
    DROP COLUMN invitation_alerted_at,
    DROP COLUMN invitation_watch_until,
    DROP COLUMN invitation_expires_at,
    DROP COLUMN invitation_uuid,
    DROP CONSTRAINT signup_requests_status_check,
    ADD CONSTRAINT signup_requests_status_check
        CHECK (status IN ('pending', 'approving', 'approved', 'rejected'));
