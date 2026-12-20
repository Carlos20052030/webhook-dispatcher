# Nuntix — webhook-dispatcher

## Stack e deploy
- Serviço em Go, PostgreSQL (migrations em `migrations/`) e Redis Streams.
- Push na `main` dispara build/deploy contínuo na VPS via GitHub Actions e `docker-compose.prod.yml`.

## Banco e enums (PostgreSQL)
- Status válidos de delivery: `pending`, `queued`, `in_flight`, `succeeded`, `dead` (não existe `failed`).
- Tabela `delivery_attempts` já tem índice `delivery_attempts_delivery_idx` em `(delivery_id, attempt_number)` (`migrations/001_init.up.sql`).
- `ResetForResend` preserva o histórico em `delivery_attempts` e não zera o contador `attempts`.
- Retenção: `internal/worker/retention.go` faz expurgo diário de `delivery_attempts` usando `finished_at` (Free: 7 dias, Pro: 90 dias).

## Rotas de entregas (`cmd/dispatcher/main.go`)
- `GET /deliveries` (protegida por `RequireJWT` upstream).
- `POST /deliveries/{id}/resend`: valida UUID (`400`), retorna `404` quando não existe/não pertence ao usuário, `409` quando não pode ser resetada, e `202` com `{ id, status, attempts }`. Erros em JSON `{ "error": "..." }`.

## Convenções
- Toda query de leitura ou alteração de entregas/tentativas deve isolar por `userID`.
- Não misturar `gofmt` em massa no mesmo commit de uma feature; usar commit dedicado de estilo quando necessário.
- Preferir stdlib para validações simples em vez de adicionar novas dependências.

## Gates obrigatórios antes de encerrar ou commitar
Execute no terminal e cole a saída real (sem resumir no condicional):
1. `gofmt -l <arquivos_alterados>` (deve sair vazio)
2. `go vet ./...`
3. `go test -race ./...` (ou informar explicitamente quais testes de integração foram pulados por falta de Postgres)
4. `git diff --stat` e `git status -sb`
