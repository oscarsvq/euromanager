package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/traconiq/tachoparser/pkg/decoder"

	// Importar certificados para sembrar el almacen de confianza con la raiz ERCA embebida
	_ "github.com/traconiq/tachoparser/internal/pkg/certificates"
)

// parseSigStatus envia data al handler y devuelve signature_verification.status.
// Si el handler responde con error de parseo, devuelve "parse_error".
func parseSigStatus(t *testing.T, data []byte) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/parse", bytes.NewReader(data))
	rec := httptest.NewRecorder()
	HandleParse(rec, req)
	if rec.Code != http.StatusOK {
		var er ErrorResponse
		_ = json.NewDecoder(rec.Body).Decode(&er)
		return "parse_error:" + er.Error
	}
	var resp ParseResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("error decodificando respuesta: %v", err)
	}
	return resp.SignatureVerification.Status
}

// --- VERDADEROS POSITIVOS: las muestras reales locales deben verificar como "valid" ---
// Estos blindan contra una sobre-correccion que invalide archivos legitimos.

func TestSignature_GenuineCard_IsValid(t *testing.T) {
	if got := parseSigStatus(t, findLocalSampleTGD(t, "C_")); got != decoder.StatusValid {
		t.Errorf("tarjeta genuina: esperaba %q, obtuve %q", decoder.StatusValid, got)
	}
}

func TestSignature_GenuineVU_IsValid(t *testing.T) {
	if got := parseSigStatus(t, findLocalSampleTGD(t, "V_")); got != decoder.StatusValid {
		t.Errorf("VU genuino: esperaba %q, obtuve %q", decoder.StatusValid, got)
	}
}

// --- VERDADEROS NEGATIVOS: la manipulacion NO debe reportarse como "valid" ---
// Este es el fallo forense critico: antes del fix, cualquiera de estos devolvia "valid".

// Manipular un byte dentro de un bloque de datos firmado debe romper la firma del bloque.
func TestSignature_TamperedVUDataBlock_NotValid(t *testing.T) {
	orig := findLocalSampleTGD(t, "V_")
	c := make([]byte, len(orig))
	copy(c, orig)
	// offset profundo, dentro de la actividad/eventos del VU (region firmada)
	c[40000] ^= 0xFF
	got := parseSigStatus(t, c)
	if got == decoder.StatusValid {
		t.Fatalf("VU con dato manipulado se reporto como VALID (fallo forense): %q", got)
	}
	if got != decoder.StatusInvalid && got != decoder.StatusError && got != decoder.StatusNoCert {
		t.Errorf("estado inesperado para VU manipulado: %q", got)
	}
}

func TestSignature_TamperedCardDataBlock_NotValid(t *testing.T) {
	orig := findLocalSampleTGD(t, "C_")
	c := make([]byte, len(orig))
	copy(c, orig)
	c[50000] ^= 0xFF
	got := parseSigStatus(t, c)
	if got == decoder.StatusValid {
		t.Fatalf("tarjeta con dato manipulado se reporto como VALID (fallo forense): %q", got)
	}
}

// Manipular la firma del CERTIFICADO de firma del VU rompe la cadena hasta ERCA.
// Antes del fix devolvia "valid" porque .Valid del certificado nunca se leia.
func TestSignature_TamperedVUCertChain_NotValid(t *testing.T) {
	orig := findLocalSampleTGD(t, "V_")
	var vu decoder.Vu
	if _, err := decoder.UnmarshalTV(orig, &vu); err != nil {
		t.Fatalf("no se pudo parsear el VU de muestra: %v", err)
	}
	certBytes := vu.SignCertificateSecondGen().Certificate
	if len(certBytes) == 0 {
		t.Skip("VU sin certificado de firma de 2a gen")
	}
	idx := bytes.Index(orig, certBytes)
	if idx < 0 {
		t.Fatal("no se localizo el certificado del VU dentro del archivo")
	}
	c := make([]byte, len(orig))
	copy(c, orig)
	// el ultimo byte del certificado forma parte de la firma ECDSA (r||s)
	c[idx+len(certBytes)-1] ^= 0xFF
	got := parseSigStatus(t, c)
	if got == decoder.StatusValid {
		t.Fatalf("VU con certificado de firma forjado se reporto como VALID (fallo forense): %q", got)
	}
	// La cadena no se puede construir -> no_cert (la CA del bloque deja de estar en el almacen).
	if got != decoder.StatusNoCert && got != decoder.StatusInvalid {
		t.Errorf("estado inesperado para certificado VU manipulado: %q", got)
	}
}

// Manipular la firma del certificado de firma de la tarjeta (gen2) rompe su cadena.
func TestSignature_TamperedCardCertChain_NotValid(t *testing.T) {
	orig := findLocalSampleTGD(t, "C_")
	var card decoder.Card
	if _, err := decoder.UnmarshalTLV(orig, &card); err != nil {
		t.Fatalf("no se pudo parsear la tarjeta de muestra: %v", err)
	}
	certBytes := card.CardSignCertificate.Certificate
	if len(certBytes) == 0 {
		t.Skip("tarjeta sin certificado de firma de 2a gen")
	}
	idx := bytes.Index(orig, certBytes)
	if idx < 0 {
		t.Fatal("no se localizo el certificado de la tarjeta dentro del archivo")
	}
	c := make([]byte, len(orig))
	copy(c, orig)
	c[idx+len(certBytes)-1] ^= 0xFF
	got := parseSigStatus(t, c)
	if got == decoder.StatusValid {
		t.Fatalf("tarjeta con certificado de firma forjado se reporto como VALID (fallo forense): %q", got)
	}
}

// buildForgedGen2Cert construye un certificado de 2a generacion estructural y criptograficamente
// valido segun el formato ASN.1 del decoder, firmado por issuerKey (NIST P-256).
func buildForgedGen2Cert(t *testing.T, car, chr uint64, subjectPub *ecdsa.PublicKey, issuerKey *ecdsa.PrivateKey) []byte {
	t.Helper()
	marshalTag := func(tag int, b []byte) []byte {
		out, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassApplication, Tag: tag, Bytes: b})
		if err != nil {
			t.Fatalf("asn1.Marshal tag %d: %v", tag, err)
		}
		return out
	}

	var carBytes, chrBytes [8]byte
	binary.BigEndian.PutUint64(carBytes[:], car)
	binary.BigEndian.PutUint64(chrBytes[:], chr)

	dpBytes, err := asn1.Marshal(asn1.ObjectIdentifier{1, 2, 840, 10045, 3, 1, 7}) // nistP256
	if err != nil {
		t.Fatalf("asn1.Marshal OID: %v", err)
	}
	ppRaw := elliptic.Marshal(elliptic.P256(), subjectPub.X, subjectPub.Y)
	pkContent := append(dpBytes, marshalTag(6, ppRaw)...)
	pkBytes, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassApplication, Tag: 73, IsCompound: true, Bytes: pkContent})
	if err != nil {
		t.Fatalf("asn1.Marshal PK: %v", err)
	}

	var bodyContent []byte
	bodyContent = append(bodyContent, marshalTag(41, []byte{0x00})...)         // CPI
	bodyContent = append(bodyContent, marshalTag(2, carBytes[:])...)          // CAR
	bodyContent = append(bodyContent, marshalTag(76, make([]byte, 7))...)     // CHA
	bodyContent = append(bodyContent, pkBytes...)                             // PK
	bodyContent = append(bodyContent, marshalTag(32, chrBytes[:])...)         // CHR
	bodyContent = append(bodyContent, marshalTag(37, []byte{0x60, 0, 0, 0})...) // CEfD (2021)
	bodyContent = append(bodyContent, marshalTag(36, []byte{0x7F, 0, 0, 0})...) // CExD (2037)

	bodyFull, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassApplication, Tag: 78, IsCompound: true, Bytes: bodyContent})
	if err != nil {
		t.Fatalf("asn1.Marshal body: %v", err)
	}

	sum := sha256.Sum256(bodyFull)
	r, s, err := ecdsa.Sign(rand.Reader, issuerKey, sum[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign cert: %v", err)
	}
	sigRaw := make([]byte, 64)
	r.FillBytes(sigRaw[:32])
	s.FillBytes(sigRaw[32:])
	sigTLV := marshalTag(55, sigRaw)

	certFull, err := asn1.Marshal(asn1.RawValue{
		Class:      asn1.ClassApplication,
		Tag:        33,
		IsCompound: true,
		Bytes:      append(bodyFull, sigTLV...),
	})
	if err != nil {
		t.Fatalf("asn1.Marshal cert: %v", err)
	}
	return certFull
}

func appendTLV(dst []byte, tag [3]byte, payload []byte) []byte {
	dst = append(dst, tag[0], tag[1], tag[2])
	var sz [2]byte
	binary.BigEndian.PutUint16(sz[:], uint16(len(payload)))
	dst = append(dst, sz[:]...)
	return append(dst, payload...)
}

// S-2 (RP-3): una cadena autofirmada fabricada por un atacante (raiz falsa -> tarjeta -> bloque firmado)
// JAMAS puede salir como "valid" ni envenenar el almacen global PKsSecondGen.
func TestSignature_ForgedSelfSignedRootGen2_Rejected(t *testing.T) {
	beforeStoreLen := len(decoder.PKsSecondGen)

	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate root key: %v", err)
	}
	cardKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate card key: %v", err)
	}

	const forgedRootID uint64 = 0xDEADBEEF00000001
	const forgedCardID uint64 = 0xDEADBEEF00000002

	// Certificado raiz autofirmado (CAR == CHR)
	forgedRootBytes := buildForgedGen2Cert(t, forgedRootID, forgedRootID, &rootKey.PublicKey, rootKey)
	forgedRootCert := decoder.CertificateSecondGen{Certificate: forgedRootBytes}
	decodeErr := forgedRootCert.Decode()
	if !errors.Is(decodeErr, decoder.ErrCertUntrustedRoot) {
		t.Fatalf("un certificado autofirmado externo debe rechazarse con ErrCertUntrustedRoot, obtuve: %v", decodeErr)
	}
	if forgedRootCert.DecodedCertificate != nil && forgedRootCert.DecodedCertificate.Valid {
		t.Fatalf("un certificado autofirmado externo nunca puede marcar Valid=true")
	}

	// Certificado de tarjeta firmado por la raiz falsa
	forgedCardBytes := buildForgedGen2Cert(t, forgedRootID, forgedCardID, &cardKey.PublicKey, rootKey)

	// Bloque de datos Gen2 (0x050102 = EF_Application_Identification gen2, 17 bytes) + firma Gen2 (0x050103)
	dataPayload := make([]byte, 17)
	dataSum := sha256.Sum256(dataPayload)
	r, s, err := ecdsa.Sign(rand.Reader, cardKey, dataSum[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign data: %v", err)
	}
	dataSig := make([]byte, 64)
	r.FillBytes(dataSig[:32])
	s.FillBytes(dataSig[32:])

	var tgd []byte
	tgd = appendTLV(tgd, [3]byte{0xC1, 0x08, 0x02}, forgedRootBytes) // CACertificate
	tgd = appendTLV(tgd, [3]byte{0xC1, 0x01, 0x02}, forgedCardBytes) // CardSignCertificate
	tgd = appendTLV(tgd, [3]byte{0x05, 0x01, 0x02}, dataPayload)     // Data block gen2
	tgd = appendTLV(tgd, [3]byte{0x05, 0x01, 0x03}, dataSig)         // Signature block gen2

	got := parseSigStatus(t, tgd)
	if got == decoder.StatusValid {
		t.Fatalf("archivo Gen2 con raiz autofirmada falsa se reporto como VALID (fallo critico S-2)")
	}
	if len(decoder.PKsSecondGen) != beforeStoreLen {
		t.Fatalf("PKsSecondGen global fue mutado durante el parseo: antes=%d despues=%d", beforeStoreLen, len(decoder.PKsSecondGen))
	}
	if _, poisoned := decoder.PKsSecondGen[forgedRootID]; poisoned {
		t.Fatalf("raiz falsa inyectada en PKsSecondGen global")
	}
}

// Verifica ausencia de data race bajo peticiones concurrentes sinteticas (corre siempre en CI).
func TestSignature_ConcurrentParse_Synthetic_NoDataRace(t *testing.T) {
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate root key: %v", err)
	}
	cardKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate card key: %v", err)
	}
	forgedRootBytes := buildForgedGen2Cert(t, 0xCAFE000000000001, 0xCAFE000000000001, &rootKey.PublicKey, rootKey)
	forgedCardBytes := buildForgedGen2Cert(t, 0xCAFE000000000001, 0xCAFE000000000002, &cardKey.PublicKey, rootKey)
	dataPayload := make([]byte, 17)
	dataSum := sha256.Sum256(dataPayload)
	r, s, err := ecdsa.Sign(rand.Reader, cardKey, dataSum[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign: %v", err)
	}
	dataSig := make([]byte, 64)
	r.FillBytes(dataSig[:32])
	s.FillBytes(dataSig[32:])

	var synthCard []byte
	synthCard = appendTLV(synthCard, [3]byte{0xC1, 0x08, 0x02}, forgedRootBytes)
	synthCard = appendTLV(synthCard, [3]byte{0xC1, 0x01, 0x02}, forgedCardBytes)
	synthCard = appendTLV(synthCard, [3]byte{0x05, 0x01, 0x02}, dataPayload)
	synthCard = appendTLV(synthCard, [3]byte{0x05, 0x01, 0x03}, dataSig)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := parseSigStatus(t, synthCard); got == decoder.StatusValid {
				t.Errorf("concurrencia sintetica: cadena autofirmada nunca puede salir valid")
			}
		}()
	}
	wg.Wait()
}

// Verifica ausencia de data race bajo peticiones concurrentes sobre muestras reales locales.
func TestSignature_ConcurrentParse_NoDataRace(t *testing.T) {
	cardData := findLocalSampleTGD(t, "C_")
	vuData := findLocalSampleTGD(t, "V_")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if got := parseSigStatus(t, cardData); got != decoder.StatusValid {
				t.Errorf("concurrencia tarjeta: esperaba valid, obtuve %q", got)
			}
		}()
		go func() {
			defer wg.Done()
			if got := parseSigStatus(t, vuData); got != decoder.StatusValid {
				t.Errorf("concurrencia VU: esperaba valid, obtuve %q", got)
			}
		}()
	}
	wg.Wait()
}
