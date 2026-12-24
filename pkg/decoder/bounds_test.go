package decoder

import (
	"reflect"
	"testing"
)

func TestParseASN1Field_MalformedHugeSliceSize_RejectedWithoutOOM(t *testing.T) {
	var target []VuCardIWRecordFirstGen
	field := reflect.ValueOf(&target).Elem()
	tinyPayload := make([]byte, 32)

	// Un contador malicioso de 100 millones sobre 32 bytes debe rechazarse antes de reservar memoria.
	_, _, _, err := parseASN1Field(
		field,
		field.Type(),
		100_000_000,
		0,
		0,
		0,
		0,
		tinyPayload,
		map[string]int{},
		map[string]int{},
	)
	if err == nil {
		t.Fatalf("expected error for malformed huge slice size, got nil (len=%d)", len(target))
	}
	if len(target) != 0 {
		t.Fatalf("expected empty slice on rejected allocation, got len=%d", len(target))
	}
}

func FuzzDecode_MalformedInputsNeverPanic(f *testing.F) {
	f.Add([]byte{0x00, 0x02, 0x00, 0x00, 0x04, 0xFF, 0xFF, 0xFF, 0xFF})
	f.Add([]byte{0x76, 0x01, 0xFF, 0xFF, 0xFF, 0xFF})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64*1024 {
			return
		}
		var card Card
		_, _ = VerifyTLV(raw, &card)
		var vu Vu
		_, _ = VerifyTV(raw, &vu)
	})
}
