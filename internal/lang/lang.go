// Package lang normalizes language identifiers between what callers send
// ("tr", "tr-TR", "turkish") and what each provider expects.
package lang

import "strings"

// Normalize returns the lower-case ISO-639-1 base code: "tr-TR" -> "tr",
// "Turkish" -> "tr". Unknown names are returned lower-cased.
func Normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	if base, _, ok := strings.Cut(strings.ReplaceAll(s, "_", "-"), "-"); ok {
		return base
	}
	if code, ok := names[s]; ok {
		return code
	}
	return s
}

// AWSLocale maps a language to the locale code AWS Transcribe requires
// ("tr" -> "tr-TR"). A full locale is passed through with canonical casing.
// It returns "" when no mapping is known; callers should then ask AWS to
// identify the language.
func AWSLocale(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "_", "-"))
	if base, region, ok := strings.Cut(s, "-"); ok && base != "" && region != "" {
		return strings.ToLower(base) + "-" + strings.ToUpper(region)
	}
	return awsLocales[Normalize(s)]
}

// awsLocales picks one default locale per language for AWS Transcribe batch
// jobs. Callers needing another variant can pass the locale directly.
var awsLocales = map[string]string{
	"ar": "ar-SA", "da": "da-DK", "de": "de-DE", "en": "en-US", "es": "es-ES",
	"fa": "fa-IR", "fi": "fi-FI", "fr": "fr-FR", "he": "he-IL", "hi": "hi-IN",
	"id": "id-ID", "it": "it-IT", "ja": "ja-JP", "ko": "ko-KR", "ms": "ms-MY",
	"nl": "nl-NL", "pl": "pl-PL", "pt": "pt-BR", "ru": "ru-RU", "sv": "sv-SE",
	"th": "th-TH", "tr": "tr-TR", "uk": "uk-UA", "vi": "vi-VN", "zh": "zh-CN",
}

// names maps the English language names Whisper-style APIs return in
// verbose_json ("turkish") to ISO-639-1 codes.
var names = map[string]string{
	"arabic": "ar", "chinese": "zh", "czech": "cs", "danish": "da", "dutch": "nl",
	"english": "en", "finnish": "fi", "french": "fr", "german": "de", "greek": "el",
	"hebrew": "he", "hindi": "hi", "hungarian": "hu", "indonesian": "id",
	"italian": "it", "japanese": "ja", "korean": "ko", "malay": "ms",
	"norwegian": "no", "persian": "fa", "polish": "pl", "portuguese": "pt",
	"romanian": "ro", "russian": "ru", "spanish": "es", "swedish": "sv",
	"thai": "th", "turkish": "tr", "ukrainian": "uk", "vietnamese": "vi",
	"azerbaijani": "az", "kazakh": "kk", "uzbek": "uz",
}
