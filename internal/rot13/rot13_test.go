package rot13

import "testing"

func TestString(t *testing.T) {
	for in, want := range map[string]string{"Hello, World 42": "Uryyb, Jbeyq 42", "abc|xyz": "nop|klm", "Чужой": "Чужой"} {
		if got := String(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
		if back := String(String(in)); back != in {
			t.Errorf("String(String(%q)) = %q", in, back)
		}
	}
}

func TestCyrillic(t *testing.T) {
	const in, want = "абв Эюя ёЁ, World 42", "рст Ноп ёЁ, World 42"
	if got := Cyrillic(in); got != want {
		t.Errorf("Cyrillic(%q) = %q, want %q", in, got, want)
	}
	if back := Cyrillic(want); back != in {
		t.Errorf("Cyrillic(%q) = %q, want %q", want, back, in)
	}
}
