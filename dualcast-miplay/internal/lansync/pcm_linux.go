//go:build linux && cgo

package lansync

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
)

type alsaFunctions struct {
	open                  func(*uintptr, string, int32, int32) int32
	setParams             func(uintptr, int32, int32, uint32, uint32, int32, uint32) int32
	hwParamsMalloc        func(*uintptr) int32
	hwParamsFree          func(uintptr)
	hwParamsAny           func(uintptr, uintptr) int32
	hwParamsSetResample   func(uintptr, uintptr, uint32) int32
	hwParamsSetAccess     func(uintptr, uintptr, int32) int32
	hwParamsSetFormat     func(uintptr, uintptr, int32) int32
	hwParamsSetChannels   func(uintptr, uintptr, uint32) int32
	hwParamsSetRateNear   func(uintptr, uintptr, *uint32, *int32) int32
	hwParamsSetPeriod     func(uintptr, uintptr, *uint32, *int32) int32
	hwParamsSetBuffer     func(uintptr, uintptr, *uint32, *int32) int32
	hwParamsGetBufferSize func(uintptr, *uint64) int32
	hwParamsApply         func(uintptr, uintptr) int32
	swParamsMalloc        func(*uintptr) int32
	swParamsFree          func(uintptr)
	swParamsCurrent       func(uintptr, uintptr) int32
	swParamsSetStart      func(uintptr, uintptr, uint64) int32
	swParamsApply         func(uintptr, uintptr) int32
	state                 func(uintptr) int32
	prepare               func(uintptr) int32
	start                 func(uintptr) int32
	drop                  func(uintptr) int32
	close                 func(uintptr) int32
	delay                 func(uintptr, *int64) int32
	write                 func(uintptr, *int16, uint64) int64
	strerror              func(int32) string
}

var loadALSA = sync.OnceValues(func() (alsaFunctions, error) {
	lib, err := purego.Dlopen("libasound.so.2", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return alsaFunctions{}, err
	}
	var a alsaFunctions
	purego.RegisterLibFunc(&a.open, lib, "snd_pcm_open")
	purego.RegisterLibFunc(&a.setParams, lib, "snd_pcm_set_params")
	purego.RegisterLibFunc(&a.hwParamsMalloc, lib, "snd_pcm_hw_params_malloc")
	purego.RegisterLibFunc(&a.hwParamsFree, lib, "snd_pcm_hw_params_free")
	purego.RegisterLibFunc(&a.hwParamsAny, lib, "snd_pcm_hw_params_any")
	purego.RegisterLibFunc(&a.hwParamsSetResample, lib, "snd_pcm_hw_params_set_rate_resample")
	purego.RegisterLibFunc(&a.hwParamsSetAccess, lib, "snd_pcm_hw_params_set_access")
	purego.RegisterLibFunc(&a.hwParamsSetFormat, lib, "snd_pcm_hw_params_set_format")
	purego.RegisterLibFunc(&a.hwParamsSetChannels, lib, "snd_pcm_hw_params_set_channels")
	purego.RegisterLibFunc(&a.hwParamsSetRateNear, lib, "snd_pcm_hw_params_set_rate_near")
	purego.RegisterLibFunc(&a.hwParamsSetPeriod, lib, "snd_pcm_hw_params_set_period_time_near")
	purego.RegisterLibFunc(&a.hwParamsSetBuffer, lib, "snd_pcm_hw_params_set_buffer_time_near")
	purego.RegisterLibFunc(&a.hwParamsGetBufferSize, lib, "snd_pcm_hw_params_get_buffer_size")
	purego.RegisterLibFunc(&a.hwParamsApply, lib, "snd_pcm_hw_params")
	purego.RegisterLibFunc(&a.swParamsMalloc, lib, "snd_pcm_sw_params_malloc")
	purego.RegisterLibFunc(&a.swParamsFree, lib, "snd_pcm_sw_params_free")
	purego.RegisterLibFunc(&a.swParamsCurrent, lib, "snd_pcm_sw_params_current")
	purego.RegisterLibFunc(&a.swParamsSetStart, lib, "snd_pcm_sw_params_set_start_threshold")
	purego.RegisterLibFunc(&a.swParamsApply, lib, "snd_pcm_sw_params")
	purego.RegisterLibFunc(&a.state, lib, "snd_pcm_state")
	purego.RegisterLibFunc(&a.prepare, lib, "snd_pcm_prepare")
	purego.RegisterLibFunc(&a.start, lib, "snd_pcm_start")
	purego.RegisterLibFunc(&a.drop, lib, "snd_pcm_drop")
	purego.RegisterLibFunc(&a.close, lib, "snd_pcm_close")
	purego.RegisterLibFunc(&a.delay, lib, "snd_pcm_delay")
	purego.RegisterLibFunc(&a.write, lib, "snd_pcm_writei")
	purego.RegisterLibFunc(&a.strerror, lib, "snd_strerror")
	return a, nil
})

type alsaPCM struct {
	a      alsaFunctions
	handle uintptr
}

func configureLowLatencyHW(a alsaFunctions, handle uintptr) int32 {
	var params uintptr
	if code := a.hwParamsMalloc(&params); code < 0 {
		return code
	}
	defer a.hwParamsFree(params)
	const s16LE, interleaved = 2, 3
	if code := a.hwParamsAny(handle, params); code < 0 {
		return code
	}
	_ = a.hwParamsSetResample(handle, params, 0)
	if code := a.hwParamsSetAccess(handle, params, interleaved); code < 0 {
		return code
	}
	if code := a.hwParamsSetFormat(handle, params, s16LE); code < 0 {
		return code
	}
	if code := a.hwParamsSetChannels(handle, params, channels); code < 0 {
		return code
	}
	actualRate := uint32(rate)
	var dir int32
	if code := a.hwParamsSetRateNear(handle, params, &actualRate, &dir); code < 0 {
		return code
	}
	if actualRate != rate {
		return -int32(syscall.EINVAL)
	}
	// Request a 4 ms period with a 32 ms ring buffer (8 periods) so USB audio
	// delay updates at finer granularity while giving headroom against jitter.
	periodUS := uint32(4000)
	dir = 0
	if code := a.hwParamsSetPeriod(handle, params, &periodUS, &dir); code < 0 {
		return code
	}
	bufferUS := uint32(32000)
	dir = 0
	if code := a.hwParamsSetBuffer(handle, params, &bufferUS, &dir); code < 0 {
		return code
	}
	if code := a.hwParamsApply(handle, params); code < 0 {
		return code
	}
	var bufferFrames uint64
	if code := a.hwParamsGetBufferSize(params, &bufferFrames); code < 0 {
		return code
	}
	var sw uintptr
	if code := a.swParamsMalloc(&sw); code < 0 {
		return code
	}
	defer a.swParamsFree(sw)
	if code := a.swParamsCurrent(handle, sw); code < 0 {
		return code
	}
	// Match snd_pcm_set_params: hold start until explicit snd_pcm_start()
	// instead of auto-starting on the first write.
	if code := a.swParamsSetStart(handle, sw, bufferFrames); code < 0 {
		return code
	}
	if code := a.swParamsApply(handle, sw); code < 0 {
		return code
	}
	return a.prepare(handle)
}

func openPCM(device string) (pcm, error) {
	a, err := loadALSA()
	if err != nil {
		return nil, fmt.Errorf("load ALSA: %w", err)
	}
	var handle uintptr
	const playback, nonblock = 0, 1
	if code := a.open(&handle, device, playback, nonblock); code < 0 {
		return nil, fmt.Errorf("open ALSA %s: %w", device, syscall.Errno(-code))
	}
	if code := configureLowLatencyHW(a, handle); code < 0 {
		const s16LE, interleaved = 2, 3
		if fallback := a.setParams(handle, s16LE, interleaved, channels, rate, 0, 32000); fallback < 0 {
			a.close(handle)
			return nil, fmt.Errorf("configure ALSA %s: %s", device, a.strerror(fallback))
		}
	}
	return &alsaPCM{a, handle}, nil
}

func (p *alsaPCM) delay() (int, error) {
	var frames int64
	if code := p.a.delay(p.handle, &frames); code < 0 {
		return 0, syscall.Errno(-code)
	}
	return int(max(0, frames)), nil
}

func (p *alsaPCM) write(samples []int16) (int, error) {
	if len(samples) < channels {
		return 0, nil
	}
	frames := p.a.write(p.handle, &samples[0], uint64(len(samples)/channels))
	runtime.KeepAlive(samples)
	if frames == -int64(syscall.EAGAIN) {
		return 0, nil
	}
	if frames < 0 {
		return 0, syscall.Errno(-frames)
	}
	return int(frames), nil
}

func (p *alsaPCM) start() error {
	const pcmStateRunning = 3
	if p.a.state(p.handle) == pcmStateRunning {
		return nil
	}
	if code := p.a.start(p.handle); code < 0 {
		if p.a.state(p.handle) == pcmStateRunning {
			return nil
		}
		return syscall.Errno(-code)
	}
	return nil
}

func (p *alsaPCM) reset() error {
	p.a.drop(p.handle)
	if code := p.a.prepare(p.handle); code < 0 {
		return syscall.Errno(-code)
	}
	return nil
}

func (p *alsaPCM) close() {
	p.a.drop(p.handle)
	p.a.close(p.handle)
}
