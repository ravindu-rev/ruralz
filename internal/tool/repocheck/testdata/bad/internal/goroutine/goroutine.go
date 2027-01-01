package goroutine

func Go(f func(), hear func(any)) {
	go func() {
		defer Catch(hear)
		f()
	}()
}

func Catch(hear func(any)) {
	if v := recover(); v != nil {
		hear(v)
	}
}
