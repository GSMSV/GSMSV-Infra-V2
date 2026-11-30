package job

import "crypto/rand"

// idAlphabet은 Contracts 상수 값 1장의 글자다 (i·l·o·u 없음).
const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// NewID는 prefix 뒤에 idAlphabet 글자 12자를 무작위로 붙인다 (규약 2.1). 예: NewID("job-").
func NewID(prefix string) string {
	b := make([]byte, 12)
	rand.Read(b)
	for i := range b {
		// 256이 32의 배수라 나머지를 써도 글자가 치우치지 않는다.
		b[i] = idAlphabet[b[i]%byte(len(idAlphabet))]
	}
	return prefix + string(b)
}
