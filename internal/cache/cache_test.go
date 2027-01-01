package cache

import "testing"

func TestLimit(t *testing.T) {
	const size = 1000 + overhead
	c := New[int](3*size, func(v []byte) int64 { return int64(len(v)) })
	for i := range 10 {
		if _, loading, ok := c.Claim(i); ok || loading != nil {
			t.Fatalf("value %d is there already", i)
		}
		_, loading, ok := c.Claim(i)
		if ok || loading == nil {
			t.Fatalf("a second caller has to load value %d too", i)
		}
		c.Finish(i, make([]byte, 1000), true)
		<-loading
		if v, _, ok := c.Claim(i); !ok || len(v) != 1000 {
			t.Fatalf("value %d wasn't kept", i)
		}
		if i > 0 {
			c.Claim(0) // used last, so it stays
		}
		if n, used := c.Held(); n != min(i+1, 3) || used != int64(n)*size {
			t.Fatalf("%d values take %d bytes", n, used)
		}
	}
	if _, _, ok := c.Claim(0); !ok {
		t.Error("the value that was used last is gone")
	}
	if _, _, ok := c.Claim(7); ok {
		t.Error("the value that was used longest ago is still there")
	}
	c.Finish(7, nil, false)
	if _, loading, ok := c.Claim(7); ok || loading != nil {
		t.Error("a load that failed was kept")
	}
	c.Finish(7, make([]byte, 5000), true)
	if n, used := c.Held(); n != 0 || used != 0 {
		t.Errorf("after a value above the limit: %d values of %d bytes", n, used)
	}
	c.Claim(1)
	c.Finish(1, nil, true)
	c.Drop(1)
	c.Drop(2)
	if n, used := c.Held(); n != 0 || used != 0 || !c.Fits(3, 3000) || c.Fits(3, 3001) {
		t.Errorf("after a drop: %d values of %d bytes", n, used)
	}
}
