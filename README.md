# VoxRouter

Birden fazla speech-to-text servisinin önünde duran tek bir uç nokta.
Her isteği o anki kota, maliyet, hız ve sağlık durumuna göre en uygun servise
yollar. Servis hata verirse sıradakine geçer.

```
uygulaman ──► POST /v1/audio/transcriptions ──► VoxRouter ──┬─► AWS Transcribe (bedava dakikalar)
             (OpenAI/Groq ile aynı format)                  ├─► Groq Whisper
                                                            ├─► Deepgram
                                                            ├─► Cloudflare Workers AI (Whisper)
                                                            ├─► Gladia
                                                            └─► OpenAI / OpenAI uyumlu herhangi bir servis
```

- **Mevcut koda dokunmadan bağlanır.** API, OpenAI/Groq'un `/audio/transcriptions`
  formatıyla aynı. Groq veya OpenAI SDK'sı kullanıyorsan sadece base URL'i değiştirirsin.
- **Kotayı servis 429 dönmeden önce bilir.** Dakikalık/günlük istek ve
  saatlik/günlük/aylık ses saniyesi limitleri ile aylık bütçeyi takip eder.
  Limiti dolan servise istek göndermez.
- **Bedava kotayı bilir.** `freeSecondsPerMonth` içindeki ses sıfır maliyetli
  sayılır. `cheapest` stratejisi önce bedava kotaları bitirir, sonra en ucuz
  ücretli servise geçer.
- **Hatadan öğrenir.**
  - 429 alınca servisin söylediği süre (`Retry-After`) kadar o servisi kullanmaz.
  - Üst üste 5xx veya zaman aşımı alınca circuit breaker açılır ve servis bir süre devre dışı kalır.
  - Her durumda istek otomatik olarak sıradaki servise geçer.
- **Her isteği kaydeder.** SQLite'ta hangi proje, hangi servis, kaç saniye ve ne
  maliyet bilgisi tutulur. Yeniden başlatınca kota durumu buradan geri yüklenir.
  İleride faturalamanın temeli de bu kayıt olacak.

## Kurulum

Go 1.27 veya üstü gerekir. WAV, Ogg (Opus/Vorbis) ve MP4/M4A dosyalarının süresi
doğrudan dosyadan okunur. Diğer formatlar için ffmpeg kuruluysa `ffprobe` kullanılır,
kurulu değilse süre dosya boyutundan tahmin edilir.

```bash
go install github.com/bykclk/voxrouter/cmd/voxrouter@latest
```

veya kaynaktan:

```bash
git clone https://github.com/bykclk/voxrouter && cd voxrouter
```

## Hızlı deneme (API anahtarı gerekmez)

```bash
go run ./cmd/voxrouter -config voxrouter.demo.yaml
```

```bash
curl -s -D - -F file=@ses.m4a http://localhost:8080/v1/audio/transcriptions
```

Demo'da üç sahte servis var:
- **aws-sim:** Ayda 2 dakika bedava.
- **groq-sim:** Ucuz ama isteklerin %30'unda 429 veriyor.
- **deepgram-sim:** Ücretli yedek.

Arka arkaya istek atınca trafiğin önce aws-sim'e, kota bitince groq-sim'e, 429
gelince de deepgram-sim'e kaydığını `X-VoxRouter-*` header'larında görürsün.

## Gerçek kurulum

```bash
cp voxrouter.example.yaml voxrouter.yaml
```

```bash
cp .env.example .env   # anahtarları doldur
```

```bash
go run ./cmd/voxrouter
```

- Anahtarı boş kalan servis "disabled" olarak listelenir ve hiç kullanılmaz.
- Sunucu açılışta hangi servisin hazır olduğunu loglar.
- AWS kimlik bilgileri standart AWS zincirinden okunur: ortam değişkenleri,
  `~/.aws` ya da instance role. AWS için ayrıca S3 bucket'ı gerekir.

Docker ile:

```bash
docker build -t voxrouter .
```

```bash
docker run -p 8080:8080 --env-file .env -v $PWD/voxrouter.yaml:/app/voxrouter.yaml -v $PWD/data:/app/data voxrouter
```

## Mevcut projeni bağlamak

Groq'a giden isteği VoxRouter'a çevirmek için iki değişiklik yeter:
- Base URL'i `https://api.groq.com/openai/v1` yerine `http://<sunucu>:8080/v1` yap.
- API anahtarını, `voxrouter.yaml` içindeki projenin anahtarıyla değiştir.

```bash
curl http://localhost:8080/v1/audio/transcriptions \
  -H "Authorization: Bearer $VOXROUTER_MYAPP_KEY" \
  -F file=@kayit.mp3 \
  -F model=auto \
  -F language=tr \
  -F response_format=verbose_json
```

### `model` alanı

| Değer | Anlamı |
|---|---|
| `auto` (veya `whisper-1` gibi tanınmayan bir isim) | Config'teki varsayılan stratejiyle yönlendir |
| `auto:cheapest`, `auto:fastest`, `auto:priority`, `auto:balanced` | Bu istek için stratejiyi değiştir |
| Bir provider `id`'si, ör. `groq` | Sadece o servise gönder, fallback yapma |

Stratejiyi `X-VoxRouter-Strategy` header'ıyla da verebilirsin.

### Desteklenen alanlar

- **Desteklenen form alanları:** `file`, `model`, `language` (`tr` veya `tr-TR`), `prompt`, `temperature`, `response_format`, `timestamp_granularities[]`.
- **`response_format` değerleri:** `json`, `text`, `verbose_json`, `srt`, `vtt`.

### Yanıt bilgileri

Her yanıtta şu header'lar bulunur:
- `X-VoxRouter-Provider`
- `X-VoxRouter-Model`
- `X-VoxRouter-Attempts`
- `X-VoxRouter-Audio-Seconds`
- `X-VoxRouter-Cost-USD`
- `X-VoxRouter-Request-Id`

`verbose_json` yanıtında ayrıca `x_voxrouter` alanı var. Bu alan hangi servislerin denendiğini, hangilerinin neden atlandığını ve maliyeti gösterir.

## Stratejiler

| Strateji | Nasıl sıralar | Ne zaman |
|---|---|---|
| `cheapest` | Bu isteğin tahmini maliyeti. Kalan bedava kota sıfır sayılır | Önce bedava dakikaları bitir, sonra en ucuza git |
| `fastest` | Ölçülen gecikme (ses saniyesi başına ms). Hiç ölçülmemiş servis bir kez denenir | Gerçek zamana yakın kullanım |
| `priority` | `priority` alanı (küçük önce) | Sabit bir fallback zinciri |
| `balanced` | Maliyet, gecikme, hata oranı ve kalan kotanın ağırlıklı toplamı (`routing.weights`) | Genel kullanım |

Hangi strateji seçilirse seçilsin, isteği alamayacak servisler önce elenir:
- Kapalı ya da anahtarı eksik olanlar
- Dosya boyutu veya ses süresi sınırını aşanlar
- O dilin izin verilmediği servisler
- Beklemede olanlar ya da limiti dolanlar

## Hata davranışı

| Servisten gelen | Router ne yapar |
|---|---|
| 429 rate limit | `Retry-After` kadar (yoksa 30 sn) o servisi kullanmaz, sıradakine geçer |
| Kota/kredi bitti (402, `insufficient_quota`) | 1 saat kullanmaz |
| 401/403 | 15 dakika kullanmaz (anahtarı kontrol et) |
| 5xx, zaman aşımı, ağ hatası | Sıradakine geçer. Üst üste 3 hatada circuit açılır: 30 sn, 60 sn ... en fazla 5 dk |
| 400 / 413 | Servisin sağlığını etkilemez, sıradakini dener |

Hiçbir servis cevap veremezse OpenAI formatında bir hata döner (`400`, `413`,
`429`, `502` veya `503`). Hata gövdesindeki `x_voxrouter` alanı her denemeyi ve
atlanan her servisin sebebini gösterir. 429 ve 503 yanıtlarında `Retry-After`
header'ı da bulunur.

## Uç noktalar

| Uç nokta | Açıklama |
|---|---|
| `POST /v1/audio/transcriptions` | Transkripsiyon |
| `GET /v1/models` | `auto`, stratejiler ve kullanılabilir servisler |
| `GET /v1/providers` | Her servisin durumu, kotası, bedava kotadan kalan, sağlık bilgisi (sadece admin) |
| `GET /v1/usage?since=month\|7d\|24h` | Toplamlar, servis ve proje bazında kullanım. Admin olmayan proje sadece kendini görür |
| `GET /v1/requests?limit=50` | Son istekler |
| `GET /health` | Anahtarsız sağlık kontrolü |

## Kod yapısı

```
cmd/voxrouter/        main: config, store, router, HTTP sunucusu
internal/stt/         ortak tipler (Provider arayüzü) ve hata sınıflandırma
internal/providers/   groq/openai/openai-compatible, deepgram, cloudflare, gladia, aws-transcribe, mock
internal/router/      planlama + fallback (router.go), stratejiler, kota, circuit breaker
internal/store/       SQLite istek kaydı, kullanım raporları, kota geri yükleme
internal/server/      HTTP API, yetkilendirme, srt/vtt
internal/audio/       ses süresi (WAV başlığı, varsa ffprobe, yoksa tahmin)
```

Yeni servis eklemek için:
1. `stt.Provider` arayüzünü uygulayan bir dosya yaz. Arayüzde tek metot var: `Transcribe`.
2. `internal/providers/providers.go` içinde yeni tipi kaydet.

## Testler

```bash
go test -race ./...
```

## Bilinen sınırlar ve sonraki adımlar

- **Gerçek servislerle denenenler:** Groq, Cloudflare Workers AI ve AWS Transcribe. OpenAI, Deepgram ve Gladia
  adaptörleri şimdilik sadece sahte sunucularla test edildi; bunlarda ilk gerçek anahtarla deneme önemli.
- **Cloudflare'de dili belirt.** `language` verilmezse model dili kendisi tespit eder, ama bu kısa bir klipte bile
  birkaç saniye ekler (denemede 0,7 sn yerine 4,4 sn). Sesin dilini biliyorsan isteğe `language` ekle.
- **AWS yavaş.** Transcribe batch job'u kısa klipte bile 10–30 sn sürer. Hız
  gerekiyorsa `fastest` stratejisi AWS'yi zamanla kendiliğinden geriye atar.
- **Uzun dosyalar bölünmüyor.** Groq ve OpenAI 25 MB'tan büyük dosyaları
  almadığı için bu dosyalar AWS ve Deepgram'e gider.
- **Sonraki sürümler için plan:**
  - Canlı akış (streaming)
  - Uzun dosyaları parçalara bölme
  - AssemblyAI ve ElevenLabs adaptörleri
  - Web panel
  - Çok sunuculu kurulum için Postgres/Redis

## Lisans

[MIT](LICENSE)
