package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"go.mau.fi/util/variationselector"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/reddit/pkg/redditchat"
)

// Unicode aliases select corresponding native images. The full native palette
// is available through image-pack import, including reactions without aliases.
var reactionAliases = map[string]string{
	"😂": "joy", "👋": "wave", "😢": "cry", "😵": "dizzy_face",
	"🤦": "facepalm", "😳": "flushed", "😬": "grimacing", "😁": "grin",
	"😍": "heart_eyes", "🤗": "hug", "😘": "kissing_heart", "😆": "laughing",
	"🤑": "money_face", "😐": "neutral_face", "😶": "no_mouth", "😡": "rage",
	"😱": "scream", "🤷": "shrug", "😴": "sleep", "🙂": "slightly_smiling",
	"😄": "smile", "😭": "sob", "😛": "stuck_out_tongue", "😎": "sunglasses",
	"😮": "surprise", "😓": "sweat", "😅": "sweat_smile", "🤔": "thinking_face_hmm",
	"👎": "thumbs_down", "👍": "thumbs_up", "😉": "wink", "😋": "yummy",
}

var skinToneRemover = strings.NewReplacer("\U0001F3FB", "", "\U0001F3FC", "", "\U0001F3FD", "", "\U0001F3FE", "", "\U0001F3FF", "")

func nativeReactionKey(value string) (string, bool) {
	name := reactionAliases[skinToneRemover.Replace(variationselector.Remove(value))]
	for _, asset := range redditchat.ReactionAssets() {
		if value == asset.Key || value == ":"+asset.Name+":" || asset.Name == name {
			return asset.Key, true
		}
	}
	return "", false
}

var reactionAssetKeyPattern = regexp.MustCompile(`^[a-z0-9]+\.(gif|png|jpe?g|webp)$`)

func newReactionHTTPClient(transport http.RoundTripper) *http.Client {
	client := redditchat.NewHTTPClient(nil, 30*time.Second, transport)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || req.URL.Scheme != "https" || req.URL.Host != "i.redd.it" {
			redirURL := req.URL.String()
			zerolog.Ctx(req.Context()).Warn().
				Int("redirect_count", len(via)).
				Str("url_shape", shape.URL(redirURL)).
				Msg("Rejected unexpected Reddit reaction image redirect")
			return errors.New("unexpected reaction image redirect")
		}
		return nil
	}
	return client
}

func (r *RedditClient) reactionImage(ctx context.Context, key string) (string, string, error) {
	asset, known := redditchat.ReactionAssetByKey(key)
	if !known {
		// Preserve unknown future keys visibly, without fetching arbitrary URLs.
		if logEvt := zerolog.Ctx(ctx).Debug(); logEvt.Enabled() {
			logEvt = logEvt.Int("key_len", len(key))
			if reactionAssetKeyPattern.MatchString(key) {
				logEvt = logEvt.Str("reaction_key", key)
			} else if strings.Contains(key, "://") {
				logEvt = logEvt.Str("url_shape", shape.URL(key))
			}
			logEvt.Msg("Unrecognized Reddit reaction key")
		}
		return key, "", nil
	}
	r.main.emojiMu.Lock()
	defer r.main.emojiMu.Unlock()
	mxc := r.main.Bridge.DB.KV.Get(ctx, database.Key("reddit_emoji_v1/key/"+key))
	if mxc == "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://i.redd.it/"+asset.Key, nil)
		if err != nil {
			return "", "", err
		}
		redditchat.SetImageHeaders(req)
		client := r.reactionClient
		if client == nil {
			var transport http.RoundTripper
			if r.transport != nil {
				transport = r.transport
			}
			client = newReactionHTTPClient(transport)
			if transport == nil {
				defer client.CloseIdleConnections()
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", "", mediaError(ctx, "Reddit reaction download", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("reddit reaction image is unavailable (HTTP %d)", resp.StatusCode)
			if isGoneStatus(resp.StatusCode) {
				err = unbridgeable(err)
			}
			return "", "", err
		}
		data, err := readMediaBounded(resp.Body, 2*1024*1024)
		if err != nil {
			return "", "", err
		}
		mime, err := imageMIME(data)
		if err != nil {
			return "", "", unbridgeableWith(err, func(e *zerolog.Event) {
				e.Str("detected_mime", http.DetectContentType(data))
			})
		}
		// Public emoji assets use unencrypted media, since a Matrix reaction key
		// cannot carry attachment decryption metadata. Private images never use this.
		uri, file, err := r.main.Bridge.Bot.UploadMedia(ctx, "", data, asset.Key, mime)
		if err != nil {
			return "", "", mediaError(ctx, "Beeper reaction upload", err)
		}
		if file != nil || uri == "" {
			return "", "", errors.New("reaction upload did not return a public media URI")
		}
		mxc = string(uri)
		r.main.Bridge.DB.KV.Set(ctx, database.Key("reddit_emoji_v1/mxc/"+mxc), key)
		r.main.Bridge.DB.KV.Set(ctx, database.Key("reddit_emoji_v1/key/"+key), mxc)
	}
	return mxc, ":" + asset.Name + ":", nil
}

func isMatrixMediaURI(uri string) bool {
	return strings.HasPrefix(uri, "mxc://") || strings.HasPrefix(uri, "localmxc://")
}

// Rooms advertise Reddit's own reaction images, so clients offer and show the
// same images as Reddit. Until every image resolves to a Matrix media URI, rooms
// keep the Unicode aliases. Already-cached images are used immediately so a
// restart doesn't downgrade rooms; the first download and upload of all images
// runs in the background, never inline with capability checks.
func (r *RedditClient) allowedReactionImages(ctx context.Context) []string {
	rc := r.main
	rc.reactionImagesMu.Lock()
	defer rc.reactionImagesMu.Unlock()
	if rc.reactionImages == nil && !rc.reactionImagesLoading && time.Now().After(rc.reactionImagesRetryAt) && rc.Bridge.BackgroundCtx != nil {
		if cached := r.cachedReactionImages(ctx); cached != nil {
			rc.reactionImages = cached
		} else {
			rc.reactionImagesLoading = true
			go r.loadReactionImages()
		}
	}
	return rc.reactionImages
}

func (r *RedditClient) cachedReactionImages(ctx context.Context) []string {
	assets := redditchat.ReactionAssets()
	images := make([]string, 0, len(assets))
	for _, asset := range assets {
		uri := r.main.Bridge.DB.KV.Get(ctx, database.Key("reddit_emoji_v1/key/"+asset.Key))
		if !isMatrixMediaURI(uri) {
			return nil
		}
		images = append(images, uri)
	}
	return images
}

func (r *RedditClient) loadReactionImages() {
	rc := r.main
	log := rc.Bridge.Log.With().Str("action", "load reaction images").Logger()
	ctx := log.WithContext(rc.Bridge.BackgroundCtx)
	assets := redditchat.ReactionAssets()
	images := make([]string, 0, len(assets))
	for _, asset := range assets {
		uri, _, err := r.reactionImage(ctx, asset.Key)
		if err == nil && !isMatrixMediaURI(uri) {
			err = fmt.Errorf("unsupported reaction image URI %q", uri)
		}
		if err != nil {
			log.Warn().Err(err).Str("reaction", asset.Name).Msg("Failed to resolve Reddit reaction image, keeping Unicode allowed reactions")
			images = nil
			break
		}
		images = append(images, uri)
	}
	rc.reactionImagesMu.Lock()
	defer rc.reactionImagesMu.Unlock()
	rc.reactionImages = images
	rc.reactionImagesLoading = false
	if images == nil {
		rc.reactionImagesRetryAt = time.Now().Add(time.Hour)
	}
}

// A reaction image that can never be fetched falls back to text.
func (r *RedditClient) reactionEmoji(ctx context.Context, key string) (string, string, error) {
	emoji, shortcode, err := r.reactionImage(ctx, key)
	if !isUnbridgeable(err) {
		return emoji, shortcode, err
	}
	asset, _ := redditchat.ReactionAssetByKey(key)
	applyUnbridgeableFields(zerolog.Ctx(ctx).Warn().Err(err).Str("reaction", asset.Name), err).Msg("Failed to fetch Reddit reaction image, using text")
	for unicode, name := range reactionAliases {
		if name == asset.Name {
			return unicode, "", nil
		}
	}
	return ":" + asset.Name + ":", "", nil
}

func (r *RedditClient) resolveOutgoingReaction(ctx context.Context, value string) (string, error) {
	if isMatrixMediaURI(value) {
		key := r.main.Bridge.DB.KV.Get(ctx, database.Key("reddit_emoji_v1/mxc/"+value))
		if _, ok := redditchat.ReactionAssetByKey(key); ok {
			return key, nil
		}
	} else if key, ok := nativeReactionKey(value); ok {
		return key, nil
	}
	return "", permanentFailure(event.MessageStatusUnsupported, "reddit only supports its own reactions")
}

var _ bridgev2.StickerImportingNetworkAPI = (*RedditClient)(nil)

const (
	reactionPackURL     = "https://www.reddit.com/chat/"
	stickerPackURL      = "https://www.reddit.com/chat/stickers"
	redditStickerPrefix = "mxc://reddit.com/sticker_"
)

func redditReactionPack() *event.ImagePackMetadata {
	return &event.ImagePackMetadata{DisplayName: "Reddit reactions", Usage: []event.ImagePackUsage{event.ImagePackUsageEmoji}, BridgedPack: &event.BridgedStickerPack{Network: "reddit", URL: reactionPackURL}}
}
func redditStickerPack() *event.ImagePackMetadata {
	return &event.ImagePackMetadata{DisplayName: "Reddit stickers", Usage: []event.ImagePackUsage{event.ImagePackUsageSticker}, BridgedPack: &event.BridgedStickerPack{Network: "reddit", URL: stickerPackURL}}
}
func (r *RedditClient) ListImagePacks(ctx context.Context) ([]*event.ImagePackMetadata, error) {
	return []*event.ImagePackMetadata{redditReactionPack(), redditStickerPack()}, nil
}
func (r *RedditClient) DownloadImagePack(ctx context.Context, packURL string) (*bridgev2.ImportedImagePack, error) {
	if packURL == stickerPackURL {
		return r.downloadStickerPack(ctx)
	} else if packURL != reactionPackURL {
		return nil, errors.New("unknown Reddit image pack")
	}
	images := make(map[string]*event.ImagePackImage)
	for _, asset := range redditchat.ReactionAssets() {
		mxc, _, err := r.reactionImage(ctx, asset.Key)
		if err != nil {
			return nil, err
		}
		images[asset.Name] = &event.ImagePackImage{URL: id.ContentURIString(mxc)}
	}
	return &bridgev2.ImportedImagePack{Shortcode: "reddit-reactions", Content: &event.ImagePackEventContent{Images: images, Metadata: *redditReactionPack()}}, nil
}

func (r *RedditClient) downloadStickerPack(ctx context.Context) (*bridgev2.ImportedImagePack, error) {
	stickers, err := r.remote().Stickers(ctx)
	if err != nil {
		return nil, wrapRedditError(err)
	}
	images := make(map[string]*event.ImagePackImage, len(stickers))
	for _, sticker := range stickers {
		cacheKey := database.Key("stickercache:" + string(sticker.URL))
		mxc := r.main.Bridge.DB.KV.Get(ctx, cacheKey)
		if mxc == "" {
			data, err := r.downloadRedditMedia(ctx, sticker.URL, nil)
			var mime string
			if err == nil {
				mime, err = imageMIME(data)
				if err != nil {
					err = unbridgeableWith(err, func(e *zerolog.Event) {
						e.Str("detected_mime", http.DetectContentType(data))
					})
				}
			}
			if err != nil {
				applyUnbridgeableFields(zerolog.Ctx(ctx).Warn().Err(err).Str("sticker", sticker.Key), err).Msg("Failed to download Reddit sticker, skipping")
				continue
			}
			uri, file, err := r.main.Bridge.Bot.UploadMedia(ctx, "", data, sticker.Key, mime)
			if err != nil {
				return nil, mediaError(ctx, "Beeper sticker upload", err)
			} else if file != nil || uri == "" {
				return nil, errors.New("sticker upload did not return a public media URI")
			}
			mxc = string(uri)
			r.main.Bridge.DB.KV.Set(ctx, cacheKey, mxc)
		}
		images[sticker.Key] = &event.ImagePackImage{URL: id.ContentURIString(mxc), Info: &event.FileInfo{
			BridgedSticker: &event.BridgedSticker{Network: "reddit", ID: sticker.Key, PackURL: stickerPackURL},
		}}
	}
	if len(images) == 0 {
		return nil, errors.New("no Reddit stickers could be imported")
	}
	return &bridgev2.ImportedImagePack{Shortcode: "reddit-stickers", Content: &event.ImagePackEventContent{Images: images, Metadata: *redditStickerPack()}}, nil
}
