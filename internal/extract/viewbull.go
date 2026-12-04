package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/transform"

	"autobot/internal/listing"
)

const (
	viewbullMaxPhotos = 10
	viewbullMaxSpecs  = 10
	// viewbullMaxSpecValue — значения длиннее (номера замен, применимость) в
	// карточке бесполезны и вытесняют остальные характеристики.
	viewbullMaxSpecValue = 120
	viewbullAttempt      = 25 * time.Second
	// viewbullHTTPAttempt — сколько ждём обычный HTTP до перехода на браузер.
	// Антибот площадки умеет не отвечать вовсе: без своего предела такой
	// запрос съедает весь лимит вызывающего и до браузера дело не доходит.
	viewbullHTTPAttempt = 15 * time.Second
	// viewbullChallengePoll — шаг ожидания объявления или проверки.
	viewbullChallengePoll = 250 * time.Millisecond
	// viewbullChallengeStep — пауза между действиями на странице проверки:
	// повторный клик по виджету или отправку формы раньше этого срока не
	// делаем, чтобы не запускать proof-of-work и POST заново.
	viewbullChallengeStep = 3 * time.Second
	// viewbullChallengeStuck — сколько ждём виджет ALTCHA на странице проверки.
	// Разметка /verify приходит вместе с HTML, поэтому виджет, которого нет
	// через этот срок, уже не появится: страница отдала другую проверку
	// (reCAPTCHA или заглушку), которую автоматически не пройти.
	viewbullChallengeStuck = 10 * time.Second
)

// viewbullSite — то, чем площадки на движке viewbull отличаются друг от друга:
// разметка, поля и проверка у baza.drom.ru и farpost.ru одинаковые.
type viewbullSite struct {
	name       string         // префикс ошибок
	photoRe    *regexp.Regexp // CDN снимков площадки
	cityPrefix string         // как площадка подписывает город в хлебных крошках
	priority   []string       // порядок характеристик в карточке
	required   []string       // характеристики, которые не вытесняются из карточки
}

var (
	bazaSite = viewbullSite{
		name:       "baza",
		photoRe:    regexp.MustCompile(`https://static\.baza\.drom\.ru/drom/[A-Za-z0-9_-]+_bulletin`),
		cityPrefix: "Дром ",
		priority:   []string{"Состояние", "Производитель", "Номер запчасти", "Наличие"},
		required:   []string{"Состояние", "Производитель", "Номер запчасти", "Наличие"},
	}
	farpostSite = viewbullSite{
		name:       "farpost",
		photoRe:    regexp.MustCompile(`https://static\.baza\.farpost\.ru/[^"'\s]*_bulletin`),
		cityPrefix: "Фарпост ",
		priority: []string{
			"Год выпуска", "Двигатель", "Мощность", "Коробка передач", "Привод",
			"Пробег", "Состояние товара", "Состояние", "Диаметр", "Ширина диска",
			"Вылет (ET)", "Сверловка (PCD)", "Количество дисков в комплекте", "Производитель",
		},
		required: []string{"Год выпуска", "Двигатель", "Мощность", "Состояние товара", "Диаметр"},
	}
)

// Viewbull разбирает объявления на движке viewbull: baza.drom.ru (запчасти и
// шины) и farpost.ru. Обычного HTTP обычно достаточно, а если площадка отдаёт
// проверку — берём страницу браузером.
type Viewbull struct {
	client  *http.Client
	browser *Browser
	site    viewbullSite
	// blocked — площадка уже отдала проверку на обычный HTTP. На этом IP она
	// будет отдавать её и дальше: лишний заход только тратит бюджет запроса,
	// который нужен браузеру.
	blocked atomic.Bool
}

// NewBaza создаёт экстрактор baza.drom.ru. browser может быть nil — тогда
// страницы, отдавшие проверку, вернут ErrBlocked.
func NewBaza(client *http.Client, browser *Browser) *Viewbull {
	return newViewbull(client, browser, bazaSite)
}

// NewFarpost создаёт экстрактор farpost.ru. browser может быть nil — тогда
// страницы, отдавшие проверку, вернут ErrBlocked.
func NewFarpost(client *http.Client, browser *Browser) *Viewbull {
	return newViewbull(client, browser, farpostSite)
}

func newViewbull(client *http.Client, browser *Browser, site viewbullSite) *Viewbull {
	if client == nil {
		client = http.DefaultClient
	}
	// Куки важны: пройденная один раз проверка площадки живёт в сессии.
	if client.Jar == nil {
		shared := *client
		if jar, err := cookiejar.New(nil); err == nil {
			shared.Jar = jar
			client = &shared
		}
	}
	return &Viewbull{client: client, browser: browser, site: site}
}

func (v *Viewbull) Extract(ctx context.Context, u *url.URL) (*listing.Listing, error) {
	var (
		body    []byte
		blocked bool
		httpErr error
	)
	if !v.blocked.Load() {
		body, blocked, httpErr = v.fetchHTTP(ctx, u.String())
		if httpErr == nil && !blocked {
			l, err := parseViewbull(body, u.String(), v.site)
			if err == nil {
				return l, nil
			}
			if !errors.Is(err, ErrNoData) {
				return nil, err
			}
		}
		if blocked || errors.Is(httpErr, ErrBlocked) {
			v.blocked.Store(true)
		}
	}

	// Проверка, зависшее соединение или обрыв: для площадок на viewbull это
	// один и тот же антибот, и браузер обычно проходит там, где обычный
	// запрос молчит. Отмену вызывающего не переигрываем.
	if ctx.Err() != nil {
		if httpErr != nil {
			return nil, httpErr
		}
		return nil, ctx.Err()
	}
	if v.browser == nil {
		if httpErr != nil {
			return nil, httpErr
		}
		return nil, fmt.Errorf("%s: %w", v.site.name, ErrBlocked)
	}
	html, err := v.fetchBrowser(ctx, u.String())
	if err != nil {
		if httpErr != nil {
			return nil, fmt.Errorf("%s: браузер: %w (http: %v)", v.site.name, err, httpErr)
		}
		return nil, err
	}
	return parseViewbull([]byte(html), u.String(), v.site)
}

// fetchHTTP качает страницу. blocked=true означает проверку площадки (/verify).
func (v *Viewbull) fetchHTTP(ctx context.Context, raw string) (body []byte, blocked bool, err error) {
	timeout := attemptTimeout(ctx, viewbullHTTPAttempt)
	if timeout <= 0 {
		return nil, false, fmt.Errorf("%s: %w", v.site.name, ctx.Err())
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", v.site.name, err)
	}
	req.Header.Set("User-Agent", dromUserAgent)
	req.Header.Set("Accept-Language", "ru-RU,ru;q=0.9")

	resp, err := v.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", v.site.name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("%s: status %d: %w", v.site.name, resp.StatusCode, ErrBlocked)
	}
	if resp.Request != nil && strings.HasPrefix(resp.Request.URL.Path, "/verify") {
		return nil, true, nil
	}

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, fmt.Errorf("%s: read body: %w", v.site.name, err)
	}
	return body, false, nil
}

// viewbullNavigate отправляет Page.navigate, не дожидаясь события load. У
// страниц с проверкой и внешними счётчиками load может не наступить вовсе, а
// разметка объявления или виджета появляется задолго до него: ждём её
// опросом, а не загрузку всех ресурсов.
func viewbullNavigate(raw string) chromedp.Action[chromedp.Void] {
	return func(ctx context.Context, t *chromedp.Target) (chromedp.Void, error) {
		res, err := cdp.Call(ctx, t, page.Navigate, page.NavigateParams{URL: raw})
		if err != nil {
			return struct{}{}, err
		}
		if res.ErrorText != "" {
			return struct{}{}, errors.New(res.ErrorText)
		}
		return struct{}{}, nil
	}
}

// fetchBrowser открывает страницу в Chromium и отдаёт готовый HTML.
func (v *Viewbull) fetchBrowser(ctx context.Context, raw string) (string, error) {
	timeout := attemptTimeout(ctx, viewbullAttempt)
	if timeout <= 0 {
		return "", fmt.Errorf("%s: %w", v.site.name, ctx.Err())
	}
	tabCtx, tabCancel := v.browser.newTab()
	defer tabCancel()

	runCtx, cancel := context.WithTimeout(tabCtx, timeout)
	defer cancel()
	// Отмена вызывающего (остановка бота) рвёт вкладку, не дожидаясь таймаута.
	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	if err := chromedp.Do(runCtx, viewbullNavigate(raw)); err != nil {
		return "", fmt.Errorf("%s: переход %s: %w", v.site.name, raw, err)
	}

	if err := v.passChallenge(runCtx); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%s: %w", v.site.name, ctx.Err())
		}
		return "", err
	}

	html, err := chromedp.Run(runCtx, chromedp.OuterHTML("html"))
	if err != nil {
		return "", fmt.Errorf("%s: %w", v.site.name, err)
	}
	return html, nil
}

// viewbullPage — состояние вкладки: объявление открылось или площадка
// показывает проверку браузера.
type viewbullPage struct {
	Ready     bool   `json:"ready"`     // разметка объявления на месте
	Challenge bool   `json:"challenge"` // страница проверки или виджет ALTCHA
	Widget    bool   `json:"widget"`    // на странице есть <altcha-widget>
	State     string `json:"state"`     // состояние виджета ALTCHA
	Submit    bool   `json:"submit"`    // форму проверки уже можно отправлять
	Captcha   bool   `json:"captcha"`   // вместо ALTCHA отдана reCAPTCHA
	Title     string `json:"title"`
	URL       string `json:"url"`
	Text      string `json:"text"` // начало текста страницы — для диагностики
}

// viewbullPageJS снимает состояние страницы. Виджет держит состояние в
// getState(): unverified, verifying, verified, error, expired, code.
const viewbullPageJS = `(() => {
  const widget = document.querySelector('altcha-widget');
  let state = '';
  try { state = widget && typeof widget.getState === 'function' ? widget.getState() : ''; } catch (e) {}
  const path = location.pathname;
  const form = document.querySelector('#grecap-form, form[action*="u="]');
  const button = document.querySelector('#send-button');
  return {
    ready: !!document.querySelector('[data-field="subject"], [data-bulletin-price]'),
    challenge: !!widget || path.startsWith('/verify') || path.startsWith('/set/sentinel') || !!form,
    widget: !!widget,
    state: state || '',
    // Кнопка «Продолжить» включается обработчиком statechange уже после
    // verified: до этого payload виджета в форму ещё не попал.
    submit: !!form && (!button || !button.disabled),
    captcha: !!document.querySelector('script[src*="recaptcha"], .g-recaptcha, iframe[src*="recaptcha"]'),
    title: document.title,
    url: location.href,
    text: ((document.body && document.body.innerText) || '').replace(/\s+/g, ' ').trim().slice(0, 180)
  };
})()`

// viewbullSolveJS запускает проверку ALTCHA. Виджет не считает proof-of-work
// сам: это делает клик по отметке «Я не робот», поэтому вызываем verify().
const viewbullSolveJS = `(() => {
  const widget = document.querySelector('altcha-widget');
  if (!widget) return 'none';
  let state = '';
  try { state = typeof widget.getState === 'function' ? widget.getState() : ''; } catch (e) {}
  if (state === 'verifying' || state === 'verified') return state;
  if (typeof widget.verify === 'function') { widget.verify(); return 'verify'; }
  const box = widget.shadowRoot && widget.shadowRoot.querySelector('input[type="checkbox"], button');
  if (box) { box.click(); return 'click'; }
  return 'wait';
})()`

// viewbullSubmitJS отправляет форму проверки — то же, что нажать «Продолжить».
// Кнопка включается только после того, как виджет положил payload в форму,
// поэтому при выключенной кнопке не спешим.
const viewbullSubmitJS = `(() => {
  const button = document.querySelector('#send-button');
  if (button) {
    if (button.disabled) return 'wait';
    button.click();
    return 'click';
  }
  const form = document.querySelector('#grecap-form, form[action*="u="]');
  if (!form) return 'none';
  if (typeof form.requestSubmit === 'function') form.requestSubmit();
  else form.submit();
  return 'submit';
})()`

// passChallenge ждёт страницу объявления. Площадка уводит подозрительный
// запрос на /verify с ALTCHA: виджет считает proof-of-work только по клику,
// поэтому браузер, который просто ждёт, видит одну и ту же проверку. Запускаем
// виджет сами, после подтверждения отправляем форму и ждём объявление.
func (v *Viewbull) passChallenge(ctx context.Context) error {
	var (
		challenged bool
		submitted  bool
		acted      time.Time
		stuckSince time.Time
		last       viewbullPage
		lastErr    error
	)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			if challenged {
				return fmt.Errorf("%s: проверка браузера (%q %s, state=%q): %q: %w",
					v.site.name, last.Title, last.URL, last.State, last.Text, ErrBlocked)
			}
			// Без проверки страница просто не открылась: в ошибку кладём, что
			// именно показал браузер, иначе причину не видно в логе.
			if last.URL != "" {
				return fmt.Errorf("%s: страница не открылась: %q %s: %q: %w",
					v.site.name, last.Title, last.URL, last.Text, ctx.Err())
			}
			if lastErr != nil {
				return fmt.Errorf("%s: страница не открылась: %w", v.site.name, lastErr)
			}
			return fmt.Errorf("%s: страница не открылась: %w", v.site.name, ctx.Err())
		case <-timer.C:
		}

		page, err := chromedp.Run(ctx, chromedp.Evaluate[viewbullPage](viewbullPageJS))
		if err != nil {
			lastErr = err
			timer.Reset(viewbullChallengePoll)
			continue
		}
		last, lastErr = page, nil
		switch {
		case page.Ready:
			return nil
		case page.Captcha:
			return fmt.Errorf("%s: проверка браузера: reCAPTCHA (%s): %w", v.site.name, page.URL, ErrBlocked)
		case page.State == "code":
			// ALTCHA просит код с картинки или аудио — автоматически не решить.
			return fmt.Errorf("%s: проверка браузера: код-задача: %w", v.site.name, ErrBlocked)
		case page.State == "verified" && page.Submit:
			// Подтверждение получено и кнопка «Продолжить» включена — значит,
			// payload уже в форме. Отправляем сразу, не выжидая паузу;
			// повторяем POST, только если страница не сменилась.
			if !submitted || time.Since(acted) >= viewbullChallengeStep {
				submitted = true
				acted = time.Now()
				_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](viewbullSubmitJS))
			}
		case page.Challenge:
			challenged = true
			switch {
			case page.Widget:
				stuckSince = time.Time{}
			case stuckSince.IsZero():
				stuckSince = time.Now()
			case time.Since(stuckSince) >= viewbullChallengeStuck:
				return fmt.Errorf("%s: проверка браузера без ALTCHA (%q %s): %q: %w",
					v.site.name, page.Title, page.URL, page.Text, ErrBlocked)
			}
			if time.Since(acted) >= viewbullChallengeStep {
				submitted = false
				acted = time.Now()
				// Переход на следующую страницу рвёт контекст выполнения —
				// ошибку самой отправки не считаем фатальной, следующий шаг
				// увидит либо объявление, либо ту же проверку.
				_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](viewbullSolveJS))
			}
		}
		// Ошибка Evaluate — обычно смена документа: опрашиваем дальше.
		timer.Reset(viewbullChallengePoll)
	}
}

// parseViewbull разбирает страницу объявления. Площадки отдают cp1251, а
// браузер — уже utf-8, поэтому кодировку определяем по содержимому.
func parseViewbull(body []byte, sourceURL string, site viewbullSite) (*listing.Listing, error) {
	var src io.Reader = bytes.NewReader(body)
	if !utf8.Valid(body) {
		src = transform.NewReader(src, charmap.Windows1251.NewDecoder())
	}
	doc, err := goquery.NewDocumentFromReader(src)
	if err != nil {
		return nil, fmt.Errorf("%s: parse html: %w", site.name, err)
	}
	doc.Find("style,script:not([type='application/ld+json'])").Remove()

	product, breadcrumbs := viewbullJSONLD(doc)

	// Признак объявления: есть карточка товара, поле темы или цена. Иначе это
	// не объявление (например, страница проверки площадки).
	subject := viewbullField(doc, "subject")
	hasPrice := doc.Find("[data-bulletin-price]").Length() > 0 || product.price > 0
	if subject == "" && !hasPrice && product.name == "" {
		return nil, ErrNoData
	}

	return &listing.Listing{
		SourceURL:   sourceURL,
		Title:       firstNonEmpty(product.name, subject, viewbullText(doc, "h1")),
		Price:       viewbullPrice(doc, product),
		City:        viewbullCity(breadcrumbs, viewbullText(doc, "h1"), site.cityPrefix),
		Description: viewbullField(doc, "text"),
		Specs:       viewbullSpecs(doc, site.priority, site.required),
		Photos:      viewbullPhotos(product, body, site.photoRe),
	}, nil
}

// viewbullJSONLD достаёт из разметки schema.org название, цену и снимки.
func viewbullJSONLD(doc *goquery.Document) (product viewbullProduct, breadcrumbs []string) {
	doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, s *goquery.Selection) {
		var raw map[string]any
		if err := json.Unmarshal([]byte(s.Text()), &raw); err != nil {
			return
		}
		switch raw["@type"] {
		case "Product":
			if name, ok := raw["name"].(string); ok {
				product.name = strings.TrimSpace(name)
			}
			if images, ok := raw["image"].([]any); ok {
				for _, img := range images {
					if s, ok := img.(string); ok {
						product.images = append(product.images, s)
					}
				}
			} else if img, ok := raw["image"].(string); ok {
				product.images = append(product.images, img)
			}
			if offers, ok := raw["offers"].(map[string]any); ok {
				if price, ok := offers["price"].(float64); ok {
					product.price = int(price)
				}
			}
		case "BreadcrumbList":
			items, _ := raw["itemListElement"].([]any)
			for _, item := range items {
				entry, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if name, ok := entry["name"].(string); ok {
					breadcrumbs = append(breadcrumbs, name)
				}
			}
		}
	})
	return product, breadcrumbs
}

type viewbullProduct struct {
	name   string
	price  int
	images []string
}

// viewbullField достаёт текст поля по data-field.
func viewbullField(doc *goquery.Document, field string) string {
	return viewbullClean(doc.Find(fmt.Sprintf(`[data-field="%s"]`, field)).First().Text())
}

func viewbullText(doc *goquery.Document, sel string) string {
	return viewbullClean(doc.Find(sel).First().Text())
}

// viewbullClean схлопывает пробелы. Стрелки-разделители «⁠» Дром вставляет для
// переноса строки — в тексте они лишние.
func viewbullClean(s string) string {
	s = strings.ReplaceAll(s, "\u2060", " ")
	return strings.Join(strings.Fields(s), " ")
}

func viewbullPrice(doc *goquery.Document, product viewbullProduct) string {
	if product.price > 0 {
		return formatRub(product.price)
	}
	if raw, ok := doc.Find("[data-bulletin-price]").First().Attr("data-bulletin-price"); ok {
		if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 0 {
			return formatRub(v)
		}
	}
	return viewbullField(doc, "price")
}

// formatRub печатает цену в виде "140 000 ₽".
func formatRub(v int) string {
	s := strconv.Itoa(v)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String() + " ₽"
}

// viewbullCity берёт город из хлебных крошек («Дром Барнаул», «Фарпост
// Владивосток»), иначе из заголовка.
func viewbullCity(breadcrumbs []string, h1, prefix string) string {
	for _, name := range breadcrumbs {
		if rest, ok := strings.CutPrefix(name, prefix); ok && rest != "" {
			return rest
		}
	}
	if idx := strings.LastIndex(h1, " в "); idx > 0 {
		return strings.TrimSpace(h1[idx+len(" в "):])
	}
	return ""
}

func viewbullSpecs(doc *goquery.Document, priority, required []string) []listing.Spec {
	var specs []listing.Spec
	doc.Find(".field").Each(func(_ int, f *goquery.Selection) {
		key := viewbullClean(f.Find(".label").First().Text())
		value := viewbullClean(f.Find(".value").First().Text())
		if key == "" || value == "" || len([]rune(value)) > viewbullMaxSpecValue {
			return
		}
		specs = append(specs, listing.Spec{Key: strings.TrimSuffix(key, ":"), Value: value})
	})
	specs = listing.OrderSpecs(specs, priority)
	return listing.TrimSpecs(specs, viewbullMaxSpecs, required)
}

// viewbullPhotos берёт снимки из разметки schema.org, иначе — по ссылкам на CDN.
func viewbullPhotos(product viewbullProduct, body []byte, photoRe *regexp.Regexp) []string {
	urls := product.images
	if len(urls) == 0 {
		urls = photoRe.FindAllString(string(body), -1)
	}

	photos := make([]string, 0, min(viewbullMaxPhotos, len(urls)))
	seen := make(map[string]struct{}, len(urls))
	for _, u := range urls {
		u = strings.ReplaceAll(u, "&amp;", "&")
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		photos = append(photos, u)
		if len(photos) == viewbullMaxPhotos {
			break
		}
	}
	return photos
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
