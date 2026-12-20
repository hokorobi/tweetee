package tweet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/api/bsky"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	lexutil "github.com/bluesky-social/indigo/lex/util"
	encoding "github.com/mattn/go-encoding"
	"golang.org/x/net/html/charset"
)

const maxThumbBytes = 950_000 // 安全マージン込み（仕様上限は 1,000,000 bytes）

// テキストから抽出されたタグやリンクを表す構造体です。
type entry struct {
	start int64
	end   int64
	text  string
}

// タグとURLを識別するための正規表現パターン
var (
	tagRe = regexp.MustCompile(`\B#\S+`)
	urlRe = regexp.MustCompile(`https?://\S+`)
)

type config struct {
	Identifier string
	Password   string
}

func PostBsky(text string) error {
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	ctx := context.Background()
	atid, err := syntax.ParseAtIdentifier(cfg.Identifier)
	if err != nil {
		return fmt.Errorf("invalid identifier: %w", err)
	}

	// ハンドル/DIDからPDSを解決してログインします。
	cli, err := atclient.LoginWithPassword(ctx, identity.DefaultDirectory(), atid, cfg.Password, "", nil)
	if err != nil {
		return fmt.Errorf("login failed: %w", err)
	}

	// ここで投稿データを作成します
	post := &bsky.FeedPost{
		Text:      text,                            // 投稿テキスト
		CreatedAt: time.Now().Format(time.RFC3339), // 投稿日時
		Langs:     []string{"ja"},                  // 言語設定
	}

	// テキストからタグを抽出し、投稿データに追加します。
	for _, entry := range extractTagsBytes(text) {
		post.Facets = append(post.Facets, &bsky.RichtextFacet{
			Features: []*bsky.RichtextFacet_Features_Elem{
				{
					RichtextFacet_Tag: &bsky.RichtextFacet_Tag{
						Tag: entry.text,
					},
				},
			},
			Index: &bsky.RichtextFacet_ByteSlice{
				ByteStart: entry.start,
				ByteEnd:   entry.end,
			},
		})
	}

	// テキストからリンクを抽出し、投稿データに追加します。
	for _, entry := range extractLinksBytes(text) {
		post.Facets = append(post.Facets, &bsky.RichtextFacet{
			Features: []*bsky.RichtextFacet_Features_Elem{
				{
					RichtextFacet_Link: &bsky.RichtextFacet_Link{
						Uri: entry.text,
					},
				},
			},
			Index: &bsky.RichtextFacet_ByteSlice{
				ByteStart: entry.start,
				ByteEnd:   entry.end,
			},
		})
		if post.Embed == nil {
			post.Embed = &bsky.FeedPost_Embed{}
		}
		if post.Embed.EmbedExternal == nil {
			addLink(cli, post, entry.text)
		}
	}

	var repo string
	if cli.AccountDID != nil {
		repo = cli.AccountDID.String()
	}

	inp := &atproto.RepoCreateRecord_Input{
		Collection: "app.bsky.feed.post",
		Repo:       repo,
		Record: &lexutil.LexiconTypeDecoder{
			Val: post,
		},
	}
	// 投稿データをBlueskyに送信します。
	_, err = atproto.RepoCreateRecord(ctx, cli, inp)
	if err != nil {
		return fmt.Errorf("error posting to bluesky: %w", err)
	}
	return nil
}

// 投稿テキストからタグを抽出する関数です。
func extractTagsBytes(text string) []entry {
	var result []entry
	matches := tagRe.FindAllStringSubmatchIndex(text, -1)
	for _, m := range matches {
		result = append(result, entry{
			text:  strings.TrimPrefix(text[m[0]:m[1]], "#"),
			start: int64(len(text[0:m[0]])),
			end:   int64(len(text[0:m[1]])),
		})
	}
	return result
}

// 投稿テキストからリンクを抽出する関数です。
func extractLinksBytes(text string) []entry {
	var result []entry
	matches := urlRe.FindAllStringSubmatchIndex(text, -1)
	for _, m := range matches {
		result = append(result, entry{
			text:  text[m[0]:m[1]],
			start: int64(len(text[0:m[0]])),
			end:   int64(len(text[0:m[1]])),
		})
	}
	return result
}

// 投稿データに外部リンクの詳細（タイトル、説明、サムネイル画像）を追加する関数です。
func addLink(cli *atclient.APIClient, post *bsky.FeedPost, link string) {
	res, _ := http.Get(link)
	if res == nil {
		return
	}
	defer res.Body.Close()

	br := bufio.NewReader(res.Body)
	var reader io.Reader = br

	data, err := br.Peek(1024)
	if err == nil {
		enc, name, _ := charset.DetermineEncoding(data, res.Header.Get("content-type"))
		if enc != nil {
			reader = enc.NewDecoder().Reader(br)
		} else if len(name) > 0 {
			enc := encoding.GetEncoding(name)
			if enc != nil {
				reader = enc.NewDecoder().Reader(br)
			}
		}
	}

	doc, err := goquery.NewDocumentFromReader(reader)
	if err != nil {
		post.Embed.EmbedExternal = &bsky.EmbedExternal{
			External: &bsky.EmbedExternal_External{
				Uri: link,
			},
		}
		return
	}

	title := doc.Find(`title`).Text()
	if title == "" {
		title, _ = doc.Find(`meta[property="og:title"]`).Attr("content")
		if title == "" {
			title = link
		}
	}
	description, _ := doc.Find(`meta[property="description"]`).Attr("content")
	if description == "" {
		description, _ = doc.Find(`meta[property="og:description"]`).Attr("content")
		if description == "" {
			description = link
		}
	}
	post.Embed.EmbedExternal = &bsky.EmbedExternal{
		External: &bsky.EmbedExternal_External{
			Description: description,
			Title:       title,
			Uri:         link,
		},
	}

	imgURL, _ := doc.Find(`meta[property="og:image"]`).Attr("content")
	if imgURL == "" || post.Embed.EmbedExternal == nil {
		return
	}
	resp, err := http.Get(imgURL)
	if err != nil || resp.StatusCode != http.StatusOK {
		return
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return
	}

	thumbBytes, mimeType, ok := prepareThumb(b, maxThumbBytes)
	if !ok {
		return
	}

	resp2, err := atproto.RepoUploadBlob(context.TODO(), cli, bytes.NewReader(thumbBytes))
	if err != nil {
		return
	}
	post.Embed.EmbedExternal.External.Thumb = &lexutil.LexBlob{
		Ref:      resp2.Blob.Ref,
		MimeType: mimeType,
		Size:     resp2.Blob.Size,
	}
}

// prepareThumb はサムネイル画像を maxBytes 以下に収まるよう整形します。
// 収まらない場合は (nil, "", false) を返し、呼び出し側で Thumb なし投稿にフォールバックします。
func prepareThumb(src []byte, maxBytes int) ([]byte, string, bool) {
	if len(src) == 0 || maxBytes <= 0 {
		return nil, "", false
	}
	if len(src) <= maxBytes {
		return src, http.DetectContentType(src), true
	}

	img, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		return nil, "", false
	}

	qualities := []int{85, 75, 65, 55, 45, 35}
	scales := []float64{1.0, 0.75, 0.5, 0.35}

	for _, scale := range scales {
		target := resizeNearest(img, scale)
		for _, q := range qualities {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, target, &jpeg.Options{Quality: q}); err != nil {
				continue
			}
			if buf.Len() <= maxBytes {
				return buf.Bytes(), "image/jpeg", true
			}
		}
	}

	return nil, "", false
}

// resizeNearest は標準ライブラリのみで画像を縮小します（横幅上限 1280px 基準）。
func resizeNearest(src image.Image, scale float64) image.Image {
	bounds := src.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return src
	}

	const maxBaseWidth = 1280
	baseScale := 1.0
	if srcW > maxBaseWidth {
		baseScale = float64(maxBaseWidth) / float64(srcW)
	}

	dstW := int(float64(srcW) * baseScale * scale)
	dstH := int(float64(srcH) * baseScale * scale)
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}
	if dstW == srcW && dstH == srcH {
		return src
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		sy := bounds.Min.Y + y*srcH/dstH
		for x := 0; x < dstW; x++ {
			sx := bounds.Min.X + x*srcW/dstW
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}

func loadConfig() (*config, error) {
	var configFile = path.Join(os.Getenv("USERPROFILE"), ".bluesky.json")
	f, err := os.Open(configFile)
	if err != nil {
		return nil, fmt.Errorf("cannot load config file: %w", err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	var cfg config
	dec.Decode(&cfg)
	return &cfg, nil
}