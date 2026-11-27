package wallet

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/basel-ax/lucky-eth/entity"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/joho/godotenv"
	hdwallet "github.com/miguelmota/go-ethereum-hdwallet"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type Blockchain struct {
	Name   string
	RpcURL string
	client *ethclient.Client
}

var blockchains []Blockchain

type Logger struct {
	logger *log.Logger
	silent bool
}

func (l *Logger) Print(v ...interface{}) {
	if !l.silent {
		l.logger.Print(v...)
	}
}

func (l *Logger) Printf(format string, v ...interface{}) {
	if !l.silent {
		l.logger.Printf(format, v...)
	}
}

// Errorf always prints, even in prod; only chatter is silenced.
func (l *Logger) Errorf(format string, v ...interface{}) {
	l.logger.Printf(format, v...)
}

func (l *Logger) Fatal(v ...interface{}) {
	l.logger.Print(v...)
	os.Exit(1)
}

func (l *Logger) Fatalf(format string, v ...interface{}) {
	l.logger.Printf(format, v...)
	os.Exit(1)
}

func (l *Logger) Println(v ...interface{}) {
	if !l.silent {
		l.logger.Println(v...)
	}
}

var logger Logger

type RowCountStats struct {
	TotalWallets   int
	AddressDerived int
	BalanceUpdated int
	Notifications  int
	Errors         int
}

const lockFilePath = "./tmp/wallet-balance-checker.lock"

const defaultLimit = 500

// updateStagingTable is a per-transaction temp table; bulk insert + one bulk update per run.
const updateStagingTable = "wallet_updates"

const updateChunkSize = 1000

// walletUpdateRow is one staged row for the bulk update. Only columns this app changes are written.
type walletUpdateRow struct {
	ID               uint      `gorm:"column:id"`
	Address          string    `gorm:"column:address"`
	Balance          string    `gorm:"column:balance"`
	BalanceUpdatedAt time.Time `gorm:"column:balance_updated_at"`
	IsNotified       bool      `gorm:"column:is_notified"`
}

func ensureTmpDir() error {
	if err := os.MkdirAll("./tmp", 0755); err != nil {
		return fmt.Errorf("failed to create tmp directory: %w", err)
	}
	return nil
}

// acquireLock uses an advisory file lock held by the kernel; it is released automatically on process exit.
func acquireLock() (*os.File, error) {
	if err := ensureTmpDir(); err != nil {
		return nil, err
	}

	lockFile, err := os.OpenFile(lockFilePath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open lock file: %w", err)
	}

	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		return nil, fmt.Errorf("another instance is already running")
	}

	return lockFile, nil
}

func releaseLock(lockFile *os.File) {
	if lockFile != nil {
		syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		lockFile.Close()
	}
}

func Run() {
	prodMode := flag.Bool("prod", false, "Run in production mode (silent console output, send telegram summary)")
	limitPtr := flag.Int("limit", 0, "Maximum number of wallets to check (overrides WALLET_CHECK_LIMIT env var)")
	rpcTimeout := flag.Duration("rpc-timeout", 30*time.Second, "Timeout for each blockchain RPC request (e.g. 30s, 1m)")
	flag.Parse()

	logger = Logger{logger: log.New(os.Stdout, "", log.LstdFlags), silent: *prodMode}

	lockFile, err := acquireLock()
	if err != nil {
		if *prodMode {
			os.Exit(0)
		}
		logger.Fatal("Failed to acquire lock: ", err)
	}
	defer releaseLock(lockFile)

	envLoaded := false

	exePath, err := os.Executable()
	if err == nil {
		exeDir := filepath.Dir(exePath)
		if err := godotenv.Load(filepath.Join(exeDir, ".env")); err == nil {
			envLoaded = true
		}
	}

	if !envLoaded {
		if err := godotenv.Load(); err == nil {
			envLoaded = true
		}
	}

	if !envLoaded {
		logger.Print("No .env file found, using environment variables")
	}

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		logger.Fatal("DATABASE_URL environment variable not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		// Silent: app logs errors itself; GORM SQL logging leaks mnemonics and floods logs.
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		logger.Fatalf("Failed to connect to database: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		// Minimal DB usage: one short-lived connection, no pool pile-up on PostgreSQL.
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		sqlDB.SetConnMaxLifetime(5 * time.Minute)
		sqlDB.SetConnMaxIdleTime(time.Minute)
		defer sqlDB.Close()
	}
	if err := db.AutoMigrate(&entity.WalletBalance{}); err != nil {
		logger.Errorf("AutoMigrate warning: %v", err)
	}

	botToken := os.Getenv("TELEGRAM_APP_BOT_TOKEN")
	if botToken == "" {
		logger.Fatal("TELEGRAM_APP_BOT_TOKEN environment variable not set")
	}
	chatIDStr := os.Getenv("TELEGRAM_CHAT_ID")
	if chatIDStr == "" {
		logger.Fatal("TELEGRAM_CHAT_ID environment variable not set")
	}
	chatID, err := strconv.ParseInt(chatIDStr, 10, 64)
	if err != nil {
		logger.Fatalf("Invalid TELEGRAM_CHAT_ID: %v", err)
	}

	topicIDStr := os.Getenv("TELEGRAM_TOPIC_ID")
	var topicID int64 = 0
	if topicIDStr != "" {
		topicID, err = strconv.ParseInt(topicIDStr, 10, 64)
		if err != nil {
			logger.Fatalf("Invalid TELEGRAM_TOPIC_ID: %v", err)
		}
	}

	bot, err := tgbotapi.NewBotAPI(botToken)
	if err != nil {
		logger.Fatalf("Failed to create Telegram bot: %v", err)
	}
	bot.Debug = false
	logger.Printf("Authorized on account %s", bot.Self.UserName)

	ethRPC := os.Getenv("ETH_RPC_URL")
	if ethRPC == "" {
		logger.Println("ETH_RPC_URL not set, using public RPC: https://cloudflare-eth.com")
		ethRPC = "https://cloudflare-eth.com"
	}
	blockchains = []Blockchain{
		{Name: "Ethereum", RpcURL: ethRPC},
		{Name: "Arbitrum", RpcURL: os.Getenv("ARBITRUM_RPC_URL")},
		{Name: "Base", RpcURL: os.Getenv("BASE_RPC_URL")},
		{Name: "BSC", RpcURL: os.Getenv("BSC_RPC_URL")},
	}

	for _, b := range blockchains {
		if b.RpcURL == "" {
			logger.Fatalf("%s_RPC_URL environment variable not set", b.Name)
		}
	}

	// One reusable HTTP client + RPC connection per chain; every request gets a timeout.
	for i := range blockchains {
		rpcClient, err := rpc.DialHTTPWithClient(blockchains[i].RpcURL, &http.Client{Timeout: *rpcTimeout})
		if err != nil {
			logger.Fatalf("Failed to connect to %s RPC %s: %v", blockchains[i].Name, blockchains[i].RpcURL, err)
		}
		blockchains[i].client = ethclient.NewClient(rpcClient)
		defer blockchains[i].client.Close()
	}

	logger.Println("Starting wallet balance check...")

	stats := &RowCountStats{}

	limit := defaultLimit
	if *limitPtr > 0 {
		limit = *limitPtr
	} else if limitStr := os.Getenv("WALLET_CHECK_LIMIT"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	// Deterministic rotation: least-recently-checked first, never-checked first, so every wallet gets processed.
	var wallets []entity.WalletBalance
	if err := db.Select("id", "lucky_six_id", "mnemonic", "address", "balance", "is_notified").
		Where("is_notified = ?", false).
		Order("balance_updated_at ASC NULLS FIRST").
		Order("id ASC").
		Limit(limit).
		Find(&wallets).Error; err != nil {
		logger.Fatalf("Failed to fetch wallets: %v", err)
	}

	stats.TotalWallets = len(wallets)
	logger.Printf("Found %d wallets to check.", len(wallets))

	// Read-only processing in memory; no DB access inside the loop.
	updates := make([]walletUpdateRow, 0, len(wallets))
	derivedPending := 0
	for i := range wallets {
		row, derived := processWallet(bot, chatID, topicID, *rpcTimeout, stats, &wallets[i])
		if derived {
			derivedPending++
		}
		updates = append(updates, row)
	}

	// Single bulk write for the whole batch.
	if err := bulkWriteUpdates(db, updates); err != nil {
		logger.Errorf("Failed to write %d wallet updates: %v", len(updates), err)
		stats.Errors++
	} else {
		stats.BalanceUpdated = len(updates)
		stats.AddressDerived = derivedPending
	}

	logger.Println("Wallet balance check finished.")

	if *prodMode {
		sendSummaryNotification(bot, chatID, topicID, stats)
	}
}

func sendTelegramMessage(bot *tgbotapi.BotAPI, chatID int64, topicID int64, text string) error {
	params := map[string]string{
		"chat_id": strconv.FormatInt(chatID, 10),
		"text":    text,
	}
	if topicID != 0 {
		params["message_thread_id"] = strconv.FormatInt(topicID, 10)
	}

	_, err := bot.MakeRequest("sendMessage", params)
	return err
}

func sendSummaryNotification(bot *tgbotapi.BotAPI, chatID int64, topicID int64, stats *RowCountStats) {
	messageText := fmt.Sprintf(
		"✅ lucky-eth: %d wallets processed\naddresses derived: %d\nbalances updated: %d\nnotifications sent: %d\nerrors: %d",
		stats.TotalWallets, stats.AddressDerived, stats.BalanceUpdated, stats.Notifications, stats.Errors,
	)
	sendTelegramMessage(bot, chatID, topicID, messageText)
}

// processWallet does everything in memory (derive address, check balances, send telegram); no DB access.
// Returns the staged update row and whether an address was derived.
func processWallet(bot *tgbotapi.BotAPI, chatID int64, topicID int64, timeout time.Duration, stats *RowCountStats, wallet *entity.WalletBalance) (walletUpdateRow, bool) {
	derived := false
	if wallet.Address == "" {
		address, err := deriveAddress(wallet.Mnemonic)
		if err != nil {
			logger.Errorf("Failed to derive address for mnemonic ID %d: %v", wallet.ID, err)
			stats.Errors++
			// Still bump balance_updated_at so this wallet rotates to the back instead of blocking every batch.
			now := time.Now()
			return walletUpdateRow{ID: wallet.ID, Address: wallet.Address, Balance: wallet.Balance, BalanceUpdatedAt: now, IsNotified: wallet.IsNotified}, false
		}
		wallet.Address = address
		derived = true
		logger.Printf("Derived address %s for wallet ID %d", wallet.Address, wallet.ID)
	}

	now := time.Now()
	wallet.BalanceUpdatedAt = &now

	for i := range blockchains {
		chain := &blockchains[i]
		balance, err := checkBalance(chain, wallet.Address, timeout)
		if err != nil {
			logger.Errorf("Error checking balance on %s for %s: %v", chain.Name, wallet.Address, err)
			stats.Errors++
			continue
		}

		if balance.Sign() > 0 {
			logger.Printf("FOUND BALANCE on %s for address %s: %s", chain.Name, wallet.Address, balance.String())

			debankURL := fmt.Sprintf("https://debank.com/profile/%s", wallet.Address)
			messageText := fmt.Sprintf("💰 Found a wallet with a balance!\n\nChain: %s\nAddress: %s\n\nView on DeBank:\n%s", chain.Name, wallet.Address, debankURL)

			if err := sendTelegramMessage(bot, chatID, topicID, messageText); err != nil {
				logger.Errorf("Failed to send Telegram notification for wallet %s: %v", wallet.Address, err)
				stats.Errors++
				return makeUpdateRow(wallet, now), derived
			}

			stats.Notifications++
			logger.Printf("Successfully sent Telegram notification for wallet %s", wallet.Address)

			wallet.Balance = balance.String()
			wallet.IsNotified = true

			return makeUpdateRow(wallet, now), derived
		}
		logger.Printf("Zero balance on %s for %s", chain.Name, wallet.Address)
	}

	return makeUpdateRow(wallet, now), derived
}

func makeUpdateRow(wallet *entity.WalletBalance, now time.Time) walletUpdateRow {
	return walletUpdateRow{
		ID:               wallet.ID,
		Address:          wallet.Address,
		Balance:          wallet.Balance,
		BalanceUpdatedAt: now,
		IsNotified:       wallet.IsNotified,
	}
}

// bulkWriteUpdates bulk-inserts all staged rows into a temp table, then applies one bulk UPDATE. One transaction per run.
func bulkWriteUpdates(db *gorm.DB, rows []walletUpdateRow) error {
	if len(rows) == 0 {
		return nil
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`CREATE TEMP TABLE ` + updateStagingTable + ` (
			id bigint NOT NULL,
			address text NOT NULL,
			balance text NOT NULL,
			balance_updated_at timestamptz NOT NULL,
			is_notified boolean NOT NULL
		) ON COMMIT DROP`).Error; err != nil {
			return fmt.Errorf("create staging table: %w", err)
		}

		if err := tx.Table(updateStagingTable).CreateInBatches(rows, updateChunkSize).Error; err != nil {
			return fmt.Errorf("bulk insert staged updates: %w", err)
		}

		if err := tx.Exec(`UPDATE wallet_balances AS w
			SET address = v.address,
				balance = v.balance,
				balance_updated_at = v.balance_updated_at,
				is_notified = v.is_notified,
				updated_at = NOW()
			FROM ` + updateStagingTable + ` AS v
			WHERE w.id = v.id AND w.deleted_at IS NULL`).Error; err != nil {
			return fmt.Errorf("bulk update wallets: %w", err)
		}

		return nil
	})
}

func deriveAddress(mnemonic string) (string, error) {
	wallet, err := hdwallet.NewFromMnemonic(mnemonic)
	if err != nil {
		return "", fmt.Errorf("failed to create wallet from mnemonic: %w", err)
	}

	path := hdwallet.MustParseDerivationPath("m/44'/60'/0'/0/0")
	account, err := wallet.Derive(path, false)
	if err != nil {
		return "", fmt.Errorf("failed to derive account: %w", err)
	}

	return account.Address.Hex(), nil
}

func checkBalance(chain *Blockchain, address string, timeout time.Duration) (*big.Int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	balance, err := chain.client.BalanceAt(ctx, common.HexToAddress(address), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get balance: %w", err)
	}

	return balance, nil
}
