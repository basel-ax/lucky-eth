# lucky-eth

`lucky-eth` is a Go-based project for working with Ethereum wallets. It includes tools for generating wallets, checking balances, and receiving notifications.

## LuckySix
This is a part of the project. All results you can get by 3 projects.    
 - [LuckySix](https://github.com/basel-ax/luckysix)
 - [LuckyEth](https://github.com/basel-ax/lucky-eth)
 - [LuckyCosmos](https://github.com/basel-ax/lucky-cosmos)

## Features

-   Derives Ethereum addresses from 12-word mnemonics.
-   Checks wallet balances on multiple blockchains:
    -   Ethereum Mainnet
    -   Arbitrum
    -   Base
    -   Binance Smart Chain (BSC)
-   Sends a notification to a specified Telegram chat via a bot if a balance greater than zero is found on any of the supported networks.
-   Updates the database to mark wallets as notified to prevent duplicate alerts.

## Configuration

The project is configured using environment variables. An `example.env` file is provided in the project root. To get started, copy it to a new file named `.env`:

```sh
cp example.env .env
```

Then, open `.env` and fill in the required values.

### Required Environment Variables

-   `DATABASE_URL`: The connection string for your PostgreSQL database.
    -   Example: `postgres://user:password@localhost:5432/database_name`
-   `TELEGRAM_APP_BOT_TOKEN`: The token for your Telegram bot, obtained from BotFather.
-   `TELEGRAM_CHAT_ID`: The unique identifier for the target chat where notifications will be sent.
-   `TELEGRAM_TOPIC_ID`: (Optional) The ID of a specific topic in a forum/group. Leave empty to send messages to the general chat.
-   `ETH_RPC_URL`: The HTTP RPC endpoint for an Ethereum mainnet node (e.g., from Infura, Alchemy, or your own node).
-   `ARBITRUM_RPC_URL`: The HTTP RPC endpoint for an Arbitrum One node.
-   `BASE_RPC_URL`: The HTTP RPC endpoint for a Base node.
-   `BSC_RPC_URL`: The HTTP RPC endpoint for a Binance Smart Chain node.

## Database

The application requires a PostgreSQL database with a `wallet_balances` table. The application will automatically attempt to migrate the database schema for the `entity.WalletBalance` struct upon startup, creating the table if it doesn't exist.

The `WalletBalance` entity is expected to have at least a `mnemonic` column populated. The application will then derive the `address`, check the `balance`, and update the record accordingly.

## How to Run

1.  **Navigate to the project root directory:**
    ```sh
    cd /path/to/lucky-eth
    ```

2.  **Ensure all dependencies are downloaded:**
    ```sh
    go mod tidy
    ```

3.  **Run the application (recommended):**
    ```sh
    go run . --prod
    ```

Or build and run the binary:
```sh
go build -o wallet-balance-checker .
./wallet-balance-checker --prod
```

## Command Line Flags

The application supports the following command line flags:

| Flag | Type | Description |
|------|------|-------------|
| `--prod` | boolean | Run in production mode. When set, console output is suppressed and a summary notification is sent to Telegram after completion. Errors and fatal errors are always printed; only normal chatter is suppressed in `--prod`. |
| `--limit` | int | Maximum number of wallets to check per run. Default is 500. Overrides `WALLET_CHECK_LIMIT` env var if set. See [Improving Frequency](#improving-frequency) for choosing the optimal value. |
| `--rpc-timeout` | duration | Timeout for each blockchain RPC request, e.g. `30s`, `1m`. Default is `30s`. Prevents a hung RPC node from stalling the run and holding the lock. |

The `WALLET_CHECK_LIMIT` environment variable sets the default batch size when `--limit` is not passed.

### Examples

**Development mode (default):**
```sh
go run .
```
This will show all log messages in the console.

**Production mode:**
```sh
go run . --prod
```
This will run silently without console output and send a summary message to Telegram when complete.

## Cron Job Setup

The wallet-balance-checker command can be scheduled to run automatically using cron.

### ⚠️ Important: Use the Compiled Binary

**Always use the pre-compiled binary** (`./wallet-balance-checker`) instead of `go run .` in cron jobs.

**Why:**
- `go run .` recompiles the entire project on every execution, adding 30-60s of overhead per run
- Go module downloads may fail or slow down if the cache is cold
- A compiled binary starts instantly (milliseconds)

Build the binary first:
```sh
cd /path/to/lucky-eth && go build -o wallet-balance-checker -ldflags="-s -w" .
```

Rebuild only when the source code changes (e.g., after a `git pull`).

### Crontab Entry

Edit your crontab file:
```sh
crontab -e
```

**Recommended setup — every 30 minutes with --limit=500** (absolute paths; `PATH` is minimal under cron):
```cron
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
*/30 * * * * cd /path/to/lucky-eth && /path/to/lucky-eth/wallet-balance-checker --prod --limit=500 >> /path/to/lucky-eth/wallet-balance-checker.log 2>&1
```

Or to suppress all output:
```cron
*/30 * * * * cd /path/to/lucky-eth && /path/to/lucky-eth/wallet-balance-checker --prod --limit=500 > /dev/null 2>&1
```

**Do not use `go run .` in cron** (e.g. `... go run . --prod --limit=...`): it recompiles on every run (+30-60s), needs a writable Go build cache/`HOME`, can fail on cold module caches, and delays lock acquisition — which used to let overlapping runs pile up and exhaust PostgreSQL connections. Build once (see above) and rebuild only after source changes. Consider adding `--rpc-timeout=30s` to guarantee a hung RPC endpoint can't stall a run.

### How It Works

-   **Lock Mechanism**: The application uses an atomic advisory file lock (`./tmp/wallet-balance-checker.lock`, `flock`) to prevent concurrent execution. The kernel releases it automatically if the process dies; there is no stale-PID problem. If the previous instance is still running, the new instance will exit silently in production mode.
-   **Production Mode**: When using `--prod` flag:
    -   Normal console output is suppressed; errors and fatal errors are still printed; SQL is never logged
    -   A Telegram summary message is sent after completion with:
        -   Number of addresses derived
        -   Number of balances updated
        -   Number of notifications sent
        -   Total rows processed
        -   Number of errors

### Minimal Database Usage

Per run the app performs exactly:

1. One `SELECT` of at most `--limit` rows (`is_notified = false`, ordered `balance_updated_at ASC NULLS FIRST, id ASC` — least-recently-checked first so every wallet is eventually processed; only the columns it needs are read; sensitive mnemonics are never logged).
2. One transaction containing: `CREATE TEMP TABLE`, **bulk insert** (`CreateInBatches`, chunks of 1000) of all changed rows, and a single **bulk update** `UPDATE wallet_balances ... FROM wallet_updates`, writing only `address`, `balance`, `balance_updated_at`, `is_notified`, `updated_at`.

No per-row `db.Save`, no writes inside the processing loop, one database connection maximum. Indexes on `is_notified` and `balance_updated_at` are created by auto-migration. RPC clients are created once per chain and reused; every RPC request has `--rpc-timeout`.

## Improving Frequency

Each wallet processed requires 4 RPC calls (Ethereum, Arbitrum, Base, BSC); database cost is now a fixed handful of queries per run regardless of `--limit`. In practice the run time is **~1 wallet per 2 seconds** (~30 wallets per minute) depending on RPC provider latency — database stalls no longer dominate.

### The Problem

If `--limit` is set too high, a single run takes longer than your cron interval. The lock mechanism then blocks subsequent runs from starting, so you get fewer runs (and Telegram messages) than expected.

**Migrating from `go run . --prod --limit=3000`:** build the binary once and drop `--limit=3000`. Example replacement for `*/30 * * * * cd /mnt/usb/projects/lucky-eth && go run . --prod --limit=3000 >> wallet-balance-checker.log 2>&1`:
```cron
*/30 * * * * cd /mnt/usb/projects/lucky-eth && /mnt/usb/projects/lucky-eth/wallet-balance-checker --prod --limit=500 --rpc-timeout=30s >> /mnt/usb/projects/lucky-eth/wallet-balance-checker.log 2>&1
```
with a prior one-time `cd /mnt/usb/projects/lucky-eth && go build -o wallet-balance-checker -ldflags="-s -w" .`. `--limit=3000` cannot finish in a 30-minute window (~1.7 h at ~1 wallet/2 s); a safe batch plus the ordered `balance_updated_at` rotation processes more per day than an oversized overlapping batch.

| Limit | Est. Run Time | With `*/30` Cron | Telegram Message Frequency |
|-------|--------------|-------------------|---------------------------|
| 3000  | ~1.7 hours   | Only 1 in ~3 runs succeeds | Every **~2 hours** |
| 1000  | ~33 minutes  | Often overlaps, ~1 in 2 succeeds | Every **~1 hour** |
| 700   | ~23 minutes  | Almost always fits | Every **30 minutes** |
| 500   | ~17 minutes  | Safe, plenty of buffer | Every **30 minutes** |
| 300   | ~10 minutes  | Very safe | Every **30 minutes** |
| 100   | ~3.5 minutes | Safe for every 5 min cron | Every **5 minutes** |

### Best `--limit` Value

**For `*/30` cron: `--limit=500` is recommended.**
- Completes in ~17 minutes (13 min buffer before next run)
- Processes **24,000 wallets/day** (48 runs × 500)
- Telegram message every 30 minutes

**Set it too low?** You process fewer wallets per day (e.g., `--limit=100` with `*/30` = 4,800/day).
**Set it too high?** Runs overlap and get blocked — daily throughput actually _decreases_.

### For Maximum Frequency (Most Telegram Messages)

Use a shorter cron interval with a proportionally smaller limit:

| Cron Interval | Recommended Limit | Est. Run Time | Msg Frequency | Daily Throughput |
|---------------|------------------|--------------|---------------|-----------------|
| `*/5` | `--limit=100` | ~3.5 min | Every 5 min | ~28,800 wallets |
| `*/10` | `--limit=200` | ~7 min | Every 10 min | ~28,800 wallets |
| `*/15` | `--limit=300` | ~10 min | Every 15 min | ~28,800 wallets |
| `*/30` | `--limit=500` | ~17 min | Every 30 min | ~24,000 wallets |

> **Key insight**: Smaller batches running more frequently process the same total wallets per day, but you get Telegram updates far more often. There is **no throughput penalty** for using a smaller limit with a tighter cron schedule — the lock mechanism ensures runs never overlap.

### Quick Start

If you want the most frequent Telegram updates, use:
```sh
# Build the binary
cd /path/to/lucky-eth && go build -o wallet-balance-checker -ldflags="-s -w" .

# Crontab: run every 5 minutes
*/5 * * * * cd /path/to/lucky-eth && ./wallet-balance-checker --prod --limit=100 >> wallet-balance-checker.log 2>&1
```

### Log Rotation

To prevent log files from growing too large, consider setting up log rotation. Add to `/etc/logrotate.d/wallet-balance-checker`:

```
/var/log/wallet-balance-checker.log {
    daily
    rotate 7
    compress
    delaycompress
    missingok
    notifempty
    create 0644 root root
}
```
