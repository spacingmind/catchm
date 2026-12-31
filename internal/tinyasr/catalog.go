package tinyasr

// revision pins the model repository: a pack changes only when this and
// its checksum change together.
const (
	revision       = "0b8ad96c026b90e3d47e20fa2b3d7b0c87a68239"
	defaultBaseURL = "https://huggingface.co/TelegramMessenger/TinyASR/resolve/" + revision + "/models"
)

// asset is one downloadable file: name on disk, and the size and SHA-256
// of the "<name>.gz" that is downloaded.
type asset struct {
	name   string
	size   int64
	sha256 string
}

// Pack is one model file: the languages of it that CatchM offers (some
// know a few more that the app has no picker entry for).
type Pack struct {
	ID        string
	Languages []string
	asset
}

// Size is the pack's download size in bytes.
func (p Pack) Size() int64 { return p.size }

// Files every pack needs: voice detection and language identification.
var (
	vadAsset = asset{name: "silero_vad.onnx", size: 1936861, sha256: "4f4fd094f7d05a852d037c5c190c91fd2c0b87047f4f788da63ad7322e7fbc13"}
	lidAsset = asset{name: "tinylid.bin", size: 3877996, sha256: "40237963d6012b31ac8a62a3efe887f0a1a1a07ed6dd99bf0b3e48b739029876"}
)

// catalog covers every language of web/src/lib/languages.ts. A language
// in two packs (English) uses the first one installed, in this order.
var catalog = []Pack{
	{ID: "en-es-it-pt", Languages: []string{"en", "es", "it", "pt"}, asset: asset{name: "en-es-it-pt.tzf", size: 32201841, sha256: "7f2dcfcf16abd076769291aff538afa48ae08697c1ec69b90c7b9896f28b2e20"}},
	{ID: "vi", Languages: []string{"vi"}, asset: asset{name: "vi.tzf", size: 36794068, sha256: "57435cb0ccc03aabd571b15fe550dcb5474f7abc75d4e7f541aaa7d5cf6d25fe"}},
	{ID: "zh", Languages: []string{"zh"}, asset: asset{name: "zh.tzf", size: 37248428, sha256: "533cd1ccf30fc6f4e0308dfa81f80f0323bacc51a927c1850a24e7a8e176bb59"}},
	{ID: "ja", Languages: []string{"ja"}, asset: asset{name: "ja.tzf", size: 38764152, sha256: "a45ae9ceefd835f445129186d305162ee40a2c7603b2c8bd762e4a51cbb303d7"}},
	{ID: "ko", Languages: []string{"ko"}, asset: asset{name: "ko.tzf", size: 37771646, sha256: "90628502ceb88b0d06f7d47a0d01f2a2c5be7ff5df940050c8a58837396a24f0"}},
	{ID: "fr-de", Languages: []string{"fr", "de"}, asset: asset{name: "fr-de.tzf", size: 32274593, sha256: "bad824503ae2250abab9004e36e863746e540209e01200a2294314e185a6b226"}},
	{ID: "en-ru-uk", Languages: []string{"en", "ru", "uk"}, asset: asset{name: "en-ru-uk.tzf", size: 33400935, sha256: "5215d4e6c90b9c119f1267862d83833ba5b6ea9c28c5df4ebefe4265e26f2f53"}},
	{ID: "nl-sv-no-da-is-af", Languages: []string{"nl"}, asset: asset{name: "nl-sv-no-da-is-af.tzf", size: 38278216, sha256: "f3953e13b986071c11fc333ae6d9ca973fc0a67e9364fb5203e4ac7082e8d234"}},
	{ID: "pl-cs-sk", Languages: []string{"pl"}, asset: asset{name: "pl-cs-sk.tzf", size: 31813763, sha256: "66ecf9a7b787e9dc77e8b1eb56357e38f309101ea8c531825b34961f8da891fd"}},
	{ID: "tr-az", Languages: []string{"tr"}, asset: asset{name: "tr-az.tzf", size: 31313496, sha256: "8c24de3262e4615cb0734a32be7ebf9e48eaddf60d9a9bfd4f95d16bb0691a78"}},
	{ID: "ar", Languages: []string{"ar"}, asset: asset{name: "ar.tzf", size: 31288180, sha256: "ab77dcb6a17fd2b4b0d0ecf1534f6b1147ab28dbabcd6e5a4c4340bdd5eeb4e3"}},
	{ID: "fa", Languages: []string{"fa"}, asset: asset{name: "fa.tzf", size: 35815690, sha256: "88dce8f9af55e337f325834222808017fe5764a35e5a8ac52375b4779808e71f"}},
	{ID: "hi-mr-ur", Languages: []string{"hi"}, asset: asset{name: "hi-mr-ur.tzf", size: 31845582, sha256: "e3e961db0dfb0fc7508b70015280a1e7aae97d5a458840ca08b7d475e59a94ed"}},
	{ID: "bn", Languages: []string{"bn"}, asset: asset{name: "bn.tzf", size: 35834382, sha256: "acf676cdf33b97072f83224a5af7af105f1a4d86d7e448b6a4afc5d387cba791"}},
	{ID: "th-lo", Languages: []string{"th"}, asset: asset{name: "th-lo.tzf", size: 36804870, sha256: "0293cfe94a3a344c308365e348570427d6436f7bcc737da961d69eedc4c2b7d8"}},
	{ID: "id-ms", Languages: []string{"id", "ms"}, asset: asset{name: "id-ms.tzf", size: 31307736, sha256: "5f4dc3a9a59b4ffbac3dfcef3cbd487c1859cb3967f38c1400e7a85230ae7eac"}},
}
