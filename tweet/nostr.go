package tweet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip19"
)

// ハッシュタグ抽出用の正規表現（#の後ろに空白・#・改行以外の文字が続く部分）
var nostrTagRe = regexp.MustCompile(`(?:^|\s)#([^\s#]+)`)

type nostrConfig struct {
	PrivateKey string   `json:"private_key"`
	Relays     []string `json:"relays"`
}

func PostNostr(text string) error {
	// 1. 設定ファイルの読み込み
	cfg, err := loadNostrConfig()
	if err != nil {
		return err
	}

	// 2. nsec形式かHex形式かを判別してデコード
	sk, err := parseSecretKey(cfg.PrivateKey)
	if err != nil {
		return err
	}

	// 3. 秘密鍵から公開鍵を算出
	pubKey, err := nostr.GetPublicKey(sk)
	if err != nil {
		return fmt.Errorf("公開鍵の算出に失敗しました: %w", err)
	}

	// 4. 投稿内容（Event）の作成（本文からハッシュタグを抽出して t タグを設定）
	ev := nostr.Event{
		PubKey:    pubKey,
		CreatedAt: nostr.Now(),
		Kind:      nostr.KindTextNote,
		Tags:      extractHashtags(text),
		Content:   text,
	}

	// 5. イベントに署名
	if err := ev.Sign(sk); err != nil {
		return fmt.Errorf("イベントの署名に失敗しました: %w", err)
	}

	// 6. 複数のリレーへ並列送信（1つでも成功すればOKとする）
	return publishToRelays(ev, cfg.Relays, 10*time.Second)
}

func loadNostrConfig() (*nostrConfig, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("ホームディレクトリの取得に失敗しました: %w", err)
	}

	configPath := filepath.Join(homeDir, ".nostr.json")
	f, err := os.Open(configPath)
	if err != nil {
		return nil, fmt.Errorf("設定ファイルの読み込みに失敗しました (%s): %w", configPath, err)
	}
	defer f.Close()

	var cfg nostrConfig
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		return nil, fmt.Errorf("設定ファイルのJSON解析に失敗しました: %w", err)
	}

	cfg.PrivateKey = strings.TrimSpace(cfg.PrivateKey)
	if cfg.PrivateKey == "" {
		return nil, errors.New("設定ファイルに private_key が指定されていません")
	}

	// 空文字や重複リレーを整理
	var relays []string
	seen := make(map[string]struct{}, len(cfg.Relays))
	for _, r := range cfg.Relays {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		relays = append(relays, r)
	}
	if len(relays) == 0 {
		return nil, errors.New("設定ファイルに有効な relays が1つも指定されていません")
	}
	cfg.Relays = relays

	return &cfg, nil
}

func parseSecretKey(rawKey string) (string, error) {
	if strings.HasPrefix(rawKey, "nsec1") {
		prefix, value, err := nip19.Decode(rawKey)
		if err != nil {
			return "", fmt.Errorf("nsecのデコードに失敗しました: %w", err)
		}
		sk, ok := value.(string)
		if !ok || prefix != "nsec" {
			return "", fmt.Errorf("不正な秘密鍵形式です (prefix: %s)", prefix)
		}
		return sk, nil
	}
	return rawKey, nil
}

func publishToRelays(ev nostr.Event, relays []string, timeout time.Duration) error {
	var (
		wg           sync.WaitGroup
		mu           sync.Mutex
		successCount int
		errs         []error
	)

	for _, url := range relays {
		wg.Add(1)
		go func(relayURL string) {
			defer wg.Done()

			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			relay, err := nostr.RelayConnect(ctx, relayURL)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: 接続失敗: %w", relayURL, err))
				mu.Unlock()
				return
			}
			defer relay.Close()

			if err := relay.Publish(ctx, ev); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: 送信失敗: %w", relayURL, err))
				mu.Unlock()
				return
			}

			mu.Lock()
			successCount++
			mu.Unlock()
		}(url)
	}

	wg.Wait()

	// すべてのリレーで失敗した場合のみエラーを返す
	if successCount == 0 {
		return fmt.Errorf("すべてのリレーへの送信に失敗しました: %w", errors.Join(errs...))
	}

	return nil
}

// 本文からハッシュタグを抽出し、Nostrの ["t", tag] タグ一覧（重複排除・小文字化）を返します。
func extractHashtags(text string) nostr.Tags {
	matches := nostrTagRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}

	var tags nostr.Tags
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		tag := strings.ToLower(strings.TrimSpace(m[1]))
		if tag == "" {
			continue
		}
		if _, exists := seen[tag]; exists {
			continue
		}
		seen[tag] = struct{}{}
		tags = append(tags, nostr.Tag{"t", tag})
	}
	return tags
}