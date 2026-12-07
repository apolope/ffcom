# Roteiro: trocar o nome dos projetos Compose da produção

Roteiro para execução **manual**, no servidor da implantação oficial (SVRUBS24IPS0101). Nada daqui roda sozinho: o PR que o acompanha só muda arquivos do repositório, e a troca dos containers em produção é feita à mão, depois do merge, seguindo este texto.

Levantamento feito em 07/12/2026, só com leitura no servidor. Compose do servidor: v5.1.4; Docker 29.5.2.

## Por que

Os composes de `deploy/` não tinham `name:` (o do canal tinha, mas `channel`). O Compose usa então o nome da pasta como nome do projeto: `central`, `channel`, `client`, `site`. Nomes genéricos assim colidem com outros produtos do mesmo host. O caso real foi o site, que dividia o projeto `site` com o do NoAr: o `--remove-orphans` de um deploy apagava o container do outro (14/11 e 04/12/2026). O site já foi corrigido (`name: ffcom-site`); este roteiro faz o mesmo com o resto:

| Componente | Projeto hoje | Projeto novo |
| --- | --- | --- |
| client | `client` | `ffcom-client` |
| central | `central` | `ffcom-central` |
| channel (canal + LiveKit) | `channel` | `ffcom-channel` |

## Estado verificado antes da troca

| Container | Serviço | Volumes montados | Redes |
| --- | --- | --- | --- |
| `ffcom-client` | `app` | nenhum | `a3s-services` (externa) |
| `ffcom-central-app` | `app` | `central_ffcom_central_avatars` | `a3s-services`, `central_internal` |
| `ffcom-central-db` | `db` | `central_ffcom_central_db` | `central_internal` |
| `ffcom-channel-app` | `app` | `channel_ffcom_channel_attachments`, `channel_ffcom_channel_runtime` | `a3s-services`, `channel_internal` |
| `ffcom-channel-db` | `db` | `channel_ffcom_channel_db` | `channel_internal` |
| `ffcom-livekit` | `livekit` | nenhum | `a3s-services` |

- Todos com `restart: unless-stopped`. Tamanhos: cada volume tem menos de 70 MB; o disco tem mais de 100 GB livres.
- Os apps usam **os bancos locais** (`ffcom-central-db` e `ffcom-channel-db`): a `DATABASE_URL` dos containers aponta para eles, e os `.env` reais não definem `DATABASE_URL`. A migração para o pg-ha **não** aconteceu; trate os dois volumes de banco como a fonte única dos dados.
- Nenhum backup automático cobre estes bancos (o backup diário do host é só do `a3s-postgres`). O único dump existente é o manual de antes do ensaio do pg-ha, em `/opt/ffcom/backups`. Por isso o backup desta troca não é opcional.
- Os volumes têm o rótulo `com.docker.compose.project` do projeto antigo. As redes `*_internal` só têm o app e o banco do próprio componente.
- Versões em produção: client `e784a25`; central `3d47e7a`; channel (imagem do contrato) `1.1.1`, com o serviço trocado pelo lançador no volume `runtime`. Os arquivos `deploy/*/docker-compose.yml` da `main` não mudaram, fora o nome, desde o deploy dessas versões.

## O que muda nos arquivos (PR)

- `name: ffcom-client`, `name: ffcom-central`, `name: ffcom-channel`.
- Volumes de central e channel passam a `external: true` com o **nome real** (`name: central_ffcom_central_db` etc.). Assim o Compose não deriva o nome do projeto, e se o volume não existir ele **falha** em vez de criar um vazio no lugar do banco. A conferência com `docker compose config` mostra os mesmos nomes de volume de antes. O custo é que, numa máquina nova, os volumes precisam ser criados antes (`docker volume create`); aceitável porque `deploy/` é só da implantação oficial.
- A rede `internal` (não externa) de cada compose passa a se chamar `ffcom-<componente>_internal`. Pode: só o app e o banco do próprio componente a usam, e os dois são recriados juntos. O DNS entre eles é o `container_name`, que não muda. `a3s-services` já era externa.
- `.github/workflows/deploy-ffcom-channel-image.yml`: `PROJECT: ffcom-channel` e novo `VOLUME_PREFIX: channel` para a conferência de volumes (o prefixo antigo deixou de depender do projeto).
- `.gitignore`: `.worktrees/` e `.artefatos/`.

**Quem hospeda o próprio servidor não é afetado.** O compose distribuído é `server-central/docker-compose.yml` / `server-channel/docker-compose.yml` (e o guia de backup se refere a eles); nenhum dos dois foi alterado. Os de `deploy/` são só da implantação oficial. As instalações de terceiros têm volumes com o prefixo da pasta deles, que não conhecemos, e por isso nenhum nome foi fixado nos arquivos de referência.

## Ordem entre merge e troca: merge primeiro

1. **Merge do PR na `main`, já dentro da janela da troca.** Até a troca terminar, qualquer deploy de central, client ou imagem do canal falha (ver abaixo), então o PR fica aberto até lá. O merge não dispara deploy: todos os workflows de deploy rodam só por tag (`central-v*`, `channel-image-v*`, `channel-v*`, `client-v*`, `site-v*`) ou `workflow_dispatch`; o `ci.yml` só roda testes.
2. **Troca manual**, usando o compose da `main` já mesclada.
3. Daí em diante, os deploys normais por tag já usam o projeto novo.

O que acontece se alguém disparar um deploy **entre o merge e a troca**: o compose novo (`ffcom-<x>`) tenta criar containers com o mesmo `container_name` dos que existem no projeto antigo. O Docker recusa (conflito de nome), o `up` falha e o job fica vermelho. Os containers antigos continuam no ar, intocados: o Compose só enxerga como seus os containers do próprio projeto, então não para nem recria os do projeto antigo, e o `--remove-orphans` só vale para o projeto novo, que está vazio (comportamento esperado do Docker/Compose, não ensaiado em produção). Sobram só uma rede `ffcom-<x>_internal` vazia e, no canal, o `chown` idempotente dos anexos, que já rodava a cada deploy. É um deploy que falha, não uma queda.

O contrário seria perigoso: fazer a troca **antes** do merge e deixar um deploy da `main` antiga rodar. O compose antigo (projeto `central`) encontraria os containers `-old` pelos rótulos e poderia religá-los, com dois Postgres no mesmo volume. Por isso: merge, depois troca.

## Como evitar um deploy no meio

- Sem tags `central-v*`, `channel-image-v*`, `channel-v*` e `client-v*` e sem `workflow_dispatch` de central/client durante a janela. O `channel-v*` manda SIGHUP para `ffcom-channel-app`: falharia com o container parado.
- Antes de começar: `gh run list --repo apolope/ffcom --status in_progress` e `--status queued` precisam voltar vazios para os workflows `deploy-ffcom-*`.
- Não reexecutar jobs antigos (re-run) de deploy durante e depois da troca, enquanto os containers `-old` existirem.
- Rode tudo numa sessão só, de cada componente, sem pausa no meio entre parar e subir.

## Pré-checagens (uma vez)

Num shell no servidor:

```bash
set -u
TS=$(date +%Y%m%d-%H%M%S); B=/opt/ffcom/backups

# 1. Compose antes: só os containers esperados, todos saudáveis
docker compose ls -a | grep -E '^(central|channel|client|ffcom-site) '
docker ps --filter name=ffcom --format '{{.Names}}  {{.Status}}  {{.Image}}'

# 2. Os nomes novos têm de estar livres, e os volumes têm de existir
docker compose ls -a | grep -E '^ffcom-(central|channel|client) ' && echo "ATENÇÃO: nome já em uso" || echo "nomes livres"
for v in central_ffcom_central_db central_ffcom_central_avatars channel_ffcom_channel_db \
         channel_ffcom_channel_attachments channel_ffcom_channel_runtime; do
  docker volume inspect "$v" -f '{{.Name}} ok' ; done

# 3. Espaço (os dados somam menos de 200 MB)
sudo df -h "$B" | tail -1

# 4. Clone limpo da main já mesclada (fora de qualquer pasta de runner)
git clone --depth 1 https://github.com/apolope/ffcom.git ~/ffcom-troca
cd ~/ffcom-troca && git log -1 --oneline
grep -n '^name:' deploy/{client,central,channel}/docker-compose.yml   # os três ffcom-*

# 5. Os .env reais (não imprimir) e as imagens em uso, que precisam existir localmente
#    (o `up` usa --pull never). Qualquer FALTA: pare aqui, antes de derrubar algo.
ls -l /opt/ffcom/envs/ffcom-central.env /opt/ffcom/envs/ffcom-channel.env
for c in ffcom-client ffcom-central-app ffcom-central-db ffcom-channel-app ffcom-channel-db ffcom-livekit; do
  i=$(docker inspect "$c" -f '{{.Config.Image}}')
  docker image inspect "$i" >/dev/null 2>&1 && echo "ok $c" || echo "FALTA $c: $i"
done

# 6. Carga do host: com disco saturado (coluna wa alta) os tempos abaixo não valem; espere
vmstat 1 5
```

Funções usadas abaixo (cole no shell):

```bash
# Impressão digital não sensível de um container: imagem, política, mounts, redes e
# hash das variáveis de ambiente (o conteúdo das variáveis nunca é impresso).
fp() {
  docker inspect "$1" -f 'image={{.Image}} restart={{.HostConfig.RestartPolicy.Name}}
{{range .Mounts}}mount={{.Name}}:{{.Destination}}
{{end}}{{range $k,$v := .NetworkSettings.Networks}}net={{$k}}
{{end}}'
  echo "env=$(docker inspect "$1" -f '{{range .Config.Env}}{{println .}}{{end}}' | sort | sha256sum | cut -c1-16)"
}

# Contagem exata de linhas de todas as tabelas de um banco: contar <container> <banco> [usuário].
contar() {
  docker exec -i "$1" psql -U "${3:-ffcom}" -d "$2" -At <<'SQL'
select format('select %L, count(*) from %I.%I', relname, schemaname, relname)
from pg_stat_user_tables order by relname \gexec
SQL
}

# Para o container, desliga o religamento automático e o renomeia para <nome>-old.
# O script de boot do host (a3s-overlay-boot-start) ignora nomes terminados em
# "-old" e só religa containers com política always/unless-stopped.
aposentar() {
  docker stop -t "${2:-30}" "$1"
  docker update --restart=no "$1"
  docker rename "$1" "$1-old"
}

# Desfaz aposentar().
reativar() {
  docker rename "$1-old" "$1"
  docker update --restart=unless-stopped "$1"
}
```

## Backup (central e channel; o client não tem dados)

Faça os dois juntos, no mesmo dia, logo antes da troca de cada componente (os dados mudam com o uso). Os arquivos ficam em `/opt/ffcom/backups` (só root), ao lado do dump antigo.

```bash
# --- central ---
docker exec ffcom-central-db pg_dump -U ffcom -Fc ffcom_central | sudo tee $B/ffcom_central-pre-troca-$TS.dump >/dev/null
sudo tar -C /var/lib/docker/volumes/central_ffcom_central_avatars/_data -czf $B/central_avatars-pre-troca-$TS.tar.gz .
contar ffcom-central-db ffcom_central | tee /tmp/central-antes.txt

# --- channel ---
docker exec ffcom-channel-db pg_dump -U ffcom -Fc ffcom_channel | sudo tee $B/ffcom_channel-pre-troca-$TS.dump >/dev/null
sudo tar -C /var/lib/docker/volumes/channel_ffcom_channel_attachments/_data -czf $B/channel_attachments-pre-troca-$TS.tar.gz .
contar ffcom-channel-db ffcom_channel | tee /tmp/channel-antes.txt
```

Conferência de verdade (não basta o arquivo existir):

```bash
# a) tamanho e integridade
sudo find $B -name "*pre-troca-$TS*" -ls
sudo gzip -t $B/central_avatars-pre-troca-$TS.tar.gz $B/channel_attachments-pre-troca-$TS.tar.gz && echo "tar.gz íntegros"

# b) o dump é legível e tem as tabelas (a contagem deve ser > 0)
for d in central channel; do
  echo "$d: $(sudo cat $B/ffcom_$d-pre-troca-$TS.dump | docker exec -i ffcom-$d-db pg_restore --list | grep -c 'TABLE DATA') tabelas com dados"
done

# c) arquivos do volume = arquivos do tar
echo "avatares: volume=$(sudo find /var/lib/docker/volumes/central_ffcom_central_avatars/_data -type f | wc -l) tar=$(sudo tar -tzf $B/central_avatars-pre-troca-$TS.tar.gz | grep -vc '/$')"
echo "anexos:   volume=$(sudo find /var/lib/docker/volumes/channel_ffcom_channel_attachments/_data -type f | wc -l) tar=$(sudo tar -tzf $B/channel_attachments-pre-troca-$TS.tar.gz | grep -vc '/$')"
```

Restauração de teste, em um Postgres descartável sem rede (confirma que o dump realmente restaura e que as contagens batem). Repita com `channel`/`ffcom_channel`:

```bash
docker run -d --name ffcom-restore-teste --network none --tmpfs /var/lib/postgresql/data \
  -e POSTGRES_PASSWORD=teste "$(docker inspect ffcom-central-db -f '{{.Config.Image}}')"
# -h 127.0.0.1: durante o initdb o Postgres temporário só atende no socket e ainda vai reiniciar
until docker exec ffcom-restore-teste pg_isready -h 127.0.0.1 -U postgres -q; do sleep 1; done
docker exec ffcom-restore-teste createdb -U postgres teste
sudo cat $B/ffcom_central-pre-troca-$TS.dump | docker exec -i ffcom-restore-teste \
  pg_restore -U postgres -d teste --no-owner --no-privileges
contar ffcom-restore-teste teste postgres | diff - /tmp/central-antes.txt && echo "restauração igual ao original"
docker rm -f ffcom-restore-teste
```

Só siga se as contagens baterem com as de `/tmp/*-antes.txt`. Com gente usando o app, uma diferença de poucas linhas pode ser só escrita entre o dump e a contagem: refaça os dois em sequência e compare de novo. As etapas abaixo refazem a contagem com o app já parado, e é essa que vale para conferir a troca.

## Etapa 1: client (menor risco: sem volume, estático)

```bash
cd ~/ffcom-troca/deploy/client
fp ffcom-client | tee /tmp/client-antes.txt
IMG_TAG=$(docker inspect ffcom-client -f '{{.Config.Image}}' | cut -d: -f2); echo "tag: $IMG_TAG"

aposentar ffcom-client 10
IMAGE_TAG=$IMG_TAG docker compose -f docker-compose.yml up -d --pull never
```

Conferência: `docker ps --filter name=ffcom-client` mostra `healthy` em até ~30 s; `docker compose ls -a` mostra `ffcom-client running(1)` e `client exited(1)`; `fp ffcom-client` igual a `/tmp/client-antes.txt` (a imagem e o hash do `env` iguais); abrir o app pelo domínio público.

Tempo fora: cerca de 10 a 20 s. Quem já está com o app aberto não percebe (a SPA já foi carregada); quem recarrega a página nesse intervalo vê erro 502 do NPM.

Volta: `docker compose -p ffcom-client -f docker-compose.yml down` (sem `-v`) e depois `reativar ffcom-client && docker start ffcom-client`.

## Etapa 2: central (banco e avatares)

Backup e contagem da seção anterior feitos agora. Depois:

```bash
cd ~/ffcom-troca/deploy/central
ENVF=/opt/ffcom/envs/ffcom-central.env
IMG_TAG=$(docker inspect ffcom-central-app -f '{{.Config.Image}}' | cut -d: -f2); echo "tag: $IMG_TAG"   # esperado: 3d47e7a
fp ffcom-central-app | tee /tmp/central-app-antes.txt
fp ffcom-central-db  | tee /tmp/central-db-antes.txt

# a configuração nova precisa resolver os mesmos volumes (nomes reais)
IMAGE_TAG=$IMG_TAG docker compose -f docker-compose.yml --env-file $ENVF config | grep -E '^name:|^    name: (central|ffcom)'

# 1) app antes (para de gravar), depois o banco
aposentar ffcom-central-app 30
contar ffcom-central-db ffcom_central > /tmp/central-antes.txt   # sem escrita em andamento
aposentar ffcom-central-db 30

# 2) sobe o projeto novo com a MESMA imagem e o MESMO .env (sem pull)
IMAGE_TAG=$IMG_TAG docker compose -f docker-compose.yml --env-file $ENVF up -d --pull never
```

Conferência:

```bash
docker ps --filter name=ffcom-central --format '{{.Names}}  {{.Status}}'      # db e app healthy
docker compose ls -a | grep -E '^(ffcom-)?central '                          # ffcom-central running(2); central exited(2)
fp ffcom-central-app | diff - /tmp/central-app-antes.txt                      # só a rede muda: central_internal -> ffcom-central_internal
fp ffcom-central-db  | diff - /tmp/central-db-antes.txt                       # idem
contar ffcom-central-db ffcom_central | diff - /tmp/central-antes.txt && echo "contagens iguais"
docker exec ffcom-central-app wget -qO- http://127.0.0.1:8080/healthz
docker logs --tail 30 ffcom-central-app
```

Também: entrar no app e abrir o perfil de alguém com avatar (confirma o volume de avatares).

Tempo fora: cerca de 40 a 90 s (parada do app e do banco, mais o `start_period` do banco saudável e o início do app). Quem está online perde a conexão do central (perfil, amigos, DMs de conta) e reconecta sozinho; o login em si é do Authentik e não cai.

Volta (qualquer ponto): 

```bash
docker compose -p ffcom-central -f docker-compose.yml --env-file $ENVF down      # nunca -v
reativar ffcom-central-db ; reativar ffcom-central-app
docker start ffcom-central-db      # espere ficar healthy (docker ps)
docker start ffcom-central-app
```

Os dados gravados pelo projeto novo ficam nos mesmos volumes, então a volta não perde nada. Se algum volume aparecer vazio ou fora do lugar, **pare**, não apague nada e restaure do backup só em último caso.

## Etapa 3: channel (banco, anexos, LiveKit, app): maior risco, por último

Faça o backup/contagem do channel imediatamente antes. Avise o grupo: as chamadas de voz caem.

```bash
cd ~/ffcom-troca/deploy/channel
ENVF=/opt/ffcom/envs/ffcom-channel.env
IMG_TAG=$(docker inspect ffcom-channel-app -f '{{.Config.Image}}' | cut -d: -f2); echo "tag: $IMG_TAG"   # esperado: 1.1.1
LK_IMG=$(docker inspect ffcom-livekit -f '{{.Config.Image}}'); echo "$LK_IMG"
docker exec ffcom-channel-app sh -c 'wget -qO- -T 5 http://127.0.0.1:${SERVER_PORT:-8080}/healthz' | tee /tmp/channel-versao-antes.txt
for c in ffcom-channel-app ffcom-channel-db ffcom-livekit; do fp $c | tee /tmp/$c-antes.txt; done

IMAGE_TAG=$IMG_TAG docker compose -f docker-compose.yml --env-file $ENVF config | grep -E '^name:|^    name: (channel|ffcom)'

# ordem de parada: app (até 40 s de shutdown gracioso), livekit, banco
aposentar ffcom-channel-app 45
contar ffcom-channel-db ffcom_channel > /tmp/channel-antes.txt   # sem escrita em andamento
aposentar ffcom-livekit 10
aposentar ffcom-channel-db 30

IMAGE_TAG=$IMG_TAG docker compose -f docker-compose.yml --env-file $ENVF up -d --pull never
```

O app continua evergreen: ele reaproveita o volume `channel_ffcom_channel_runtime`, então sobe na mesma versão do serviço que estava rodando (confira `/tmp/channel-versao-antes.txt` contra o `/healthz` depois). Não passe `--pull always` aqui.

Conferência:

```bash
docker ps --filter name=ffcom-channel --filter name=ffcom-livekit --format '{{.Names}}  {{.Status}}'   # app e db healthy; livekit Up
docker compose ls -a | grep -E '^(ffcom-)?channel '                                                      # ffcom-channel running(3); channel exited(3)
for c in ffcom-channel-app ffcom-channel-db ffcom-livekit; do fp $c | diff - /tmp/$c-antes.txt; done      # só a rede interna muda
docker exec ffcom-channel-app sh -c 'wget -qO- -T 5 http://127.0.0.1:${SERVER_PORT:-8080}/healthz' | diff - /tmp/channel-versao-antes.txt && echo "mesma versão"
contar ffcom-channel-db ffcom_channel | diff - /tmp/channel-antes.txt && echo "contagens iguais"
docker logs --tail 40 ffcom-livekit | tail -n 15
```

Também: abrir um canal, ver uma imagem enviada antes (volume de anexos), mandar uma mensagem e entrar numa sala de voz (LiveKit conectando com mídia).

Tempo fora: cerca de 1,5 a 3 min (até 40 s do desligamento gracioso do app, o banco saudável, e o `start_period` de 30 s do app). As conexões WebSocket caem e reconectam sozinhas; **as chamadas de voz caem** (o LiveKit reinicia) e é preciso entrar de novo na sala.

Volta:

```bash
docker compose -p ffcom-channel -f docker-compose.yml --env-file $ENVF down       # nunca -v
reativar ffcom-channel-db ; reativar ffcom-livekit ; reativar ffcom-channel-app
docker start ffcom-channel-db      # espere healthy
docker start ffcom-livekit
docker start ffcom-channel-app
```

## Se a troca for desfeita

Com a volta feita e o PR ainda na `main`, o próximo deploy do componente falha por conflito de nome. Reverta o commit do PR antes de publicar qualquer tag. Se só parte dos componentes voltou, reverta só os arquivos deles.

## Depois da troca

- Observação de alguns dias com os containers `-old` parados (ocupam quase nada). Eles ainda carregam os rótulos do projeto antigo: **ninguém roda `docker compose -p central|channel|client`** nesse período, e nada de reexecutar deploy antigo.
- Primeiro deploy normal por tag de cada componente: confirme que o job passa e que `docker compose ls -a` continua mostrando só `ffcom-*` rodando.
- Quando estiver satisfeito: `docker rm ffcom-client-old ffcom-central-app-old ffcom-central-db-old ffcom-channel-app-old ffcom-channel-db-old ffcom-livekit-old` e remova as redes antigas já vazias: `docker network rm central_internal channel_internal` (`docker network ls` confirma que estão vazias). **Nunca** `docker volume rm` nem `down -v`: os volumes `central_*` e `channel_*` são os de produção, agora fixados por nome.
- Apague `~/ffcom-troca` e os temporários em `/tmp`. Mantenha os dumps de `/opt/ffcom/backups`.
- Os volumes continuam com o rótulo do projeto antigo (`com.docker.compose.project=central`); isso é inofensivo porque são `external` e o Compose não os gerencia.
- Atualize `docs/architecture.md` se algo divergir do que está escrito aqui.

## O que este roteiro não cobre

- Migração dos bancos para o pg-ha (continua pendente; a troca do projeto não depende dela).
- O site (`ffcom-site`), que já tem projeto próprio.
