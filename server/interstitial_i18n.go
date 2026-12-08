package server

// Text of the connecting interstitial (interstitial.go), one table per UI
// language. English is the reference; a missing key falls back to it at
// runtime and TestInterstitialStringsComplete keeps the tables in sync.

import "strings"

const (
	interstitialRepo   = "https://github.com/topcheer/etunnel"
	interstitialGgcode = "https://github.com/topcheer/ggcode"
)

var interstitialStrings = map[string]map[string]string{
	"en": {
		"connecting": "Connecting to {host}…",
		"continue":   "Continue",
		"via":        `via the free <a href="` + interstitialRepo + `">etunnel</a> tunnel · built with <a href="` + interstitialGgcode + `">ggcode</a>, the AI coding agent that runs in your terminal`,
	},
	"zh-CN": {
		"connecting": "正在连接 {host}…",
		"continue":   "继续",
		"via":        `由 <a href="` + interstitialRepo + `">etunnel</a> 免费隧道提供 · 用 <a href="` + interstitialGgcode + `">ggcode</a> 构建 —— 运行在终端里的 AI 编程助手`,
	},
	"ja": {
		"connecting": "{host} に接続しています…",
		"continue":   "続ける",
		"via":        `<a href="` + interstitialRepo + `">etunnel</a> の無料トンネル経由 · ターミナルで動く AI コーディングエージェント <a href="` + interstitialGgcode + `">ggcode</a> で開発`,
	},
	"ko": {
		"connecting": "{host}에 연결하는 중…",
		"continue":   "계속",
		"via":        `<a href="` + interstitialRepo + `">etunnel</a> 무료 터널 경유 · 터미널에서 동작하는 AI 코딩 에이전트 <a href="` + interstitialGgcode + `">ggcode</a>로 만들었습니다`,
	},
	"de": {
		"connecting": "Verbindung zu {host} wird hergestellt…",
		"continue":   "Weiter",
		"via":        `über den kostenlosen <a href="` + interstitialRepo + `">etunnel</a>-Tunnel · entwickelt mit <a href="` + interstitialGgcode + `">ggcode</a>, dem KI-Coding-Agenten fürs Terminal`,
	},
	"fr": {
		"connecting": "Connexion à {host}…",
		"continue":   "Continuer",
		"via":        `via le tunnel gratuit <a href="` + interstitialRepo + `">etunnel</a> · réalisé avec <a href="` + interstitialGgcode + `">ggcode</a>, l'agent de codage par IA qui tourne dans votre terminal`,
	},
	"es": {
		"connecting": "Conectando con {host}…",
		"continue":   "Continuar",
		"via":        `a través del túnel gratuito de <a href="` + interstitialRepo + `">etunnel</a> · hecho con <a href="` + interstitialGgcode + `">ggcode</a>, el agente de programación con IA que corre en tu terminal`,
	},
	"pt-BR": {
		"connecting": "Conectando a {host}…",
		"continue":   "Continuar",
		"via":        `pelo túnel gratuito do <a href="` + interstitialRepo + `">etunnel</a> · feito com <a href="` + interstitialGgcode + `">ggcode</a>, o agente de programação com IA que roda no seu terminal`,
	},
	"it": {
		"connecting": "Connessione a {host}…",
		"continue":   "Continua",
		"via":        `tramite il tunnel gratuito di <a href="` + interstitialRepo + `">etunnel</a> · realizzato con <a href="` + interstitialGgcode + `">ggcode</a>, l'agente di coding con IA che gira nel tuo terminale`,
	},
	"ru": {
		"connecting": "Подключение к {host}…",
		"continue":   "Продолжить",
		"via":        `через бесплатный туннель <a href="` + interstitialRepo + `">etunnel</a> · сделано с помощью <a href="` + interstitialGgcode + `">ggcode</a> — ИИ-агента для программирования в терминале`,
	},
	"ar": {
		"connecting": "جارٍ الاتصال بـ {host}…",
		"continue":   "متابعة",
		"via":        `عبر نفق <a href="` + interstitialRepo + `">etunnel</a> المجاني · صُنع باستخدام <a href="` + interstitialGgcode + `">ggcode</a>، وكيل البرمجة بالذكاء الاصطناعي الذي يعمل في طرفيتك`,
	},
}

var interstitialKeys = []string{"connecting", "continue", "via"}

// interstitialText looks key up for lang, falling back to English.
func interstitialText(lang, key string) string {
	if d := interstitialStrings[lang]; d != nil {
		if v, ok := d[key]; ok {
			return v
		}
	}
	return interstitialStrings["en"][key]
}

// interstitialHasLang reports whether lang has a table of its own.
func interstitialHasLang(lang string) bool {
	d := interstitialStrings[lang]
	return d != nil && len(d) == len(interstitialKeys) && strings.Contains(d["connecting"], "{host}")
}
