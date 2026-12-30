package conf

import (
	"time"

	middlewarev1 "github.com/omalloc/tavern/api/defined/v1/middleware"
	"github.com/omalloc/tavern/pkg/mapstruct"
)

type Bootstrap struct {
	Strict   bool      `json:"strict" yaml:"strict"`
	Hostname string    `json:"hostname" yaml:"hostname"`
	PidFile  string    `json:"pidfile" yaml:"pidfile"`
	Logger   *Logger   `json:"logger" yaml:"logger"`
	Server   *Server   `json:"server" yaml:"server"`
	Plugin   []*Plugin `json:"plugin" yaml:"plugin"`
	Upstream *Upstream `json:"upstream" yaml:"upstream"`
	Storage  *Storage  `json:"storage" yaml:"storage"`
}

type Logger struct {
	Level      string `json:"level" yaml:"level"`
	Path       string `json:"path" yaml:"path"`
	Caller     bool   `json:"caller" yaml:"caller"`
	TraceID    bool   `json:"traceid" yaml:"traceid"`
	MaxSize    int    `json:"max_size" yaml:"max_size"`
	MaxAge     int    `json:"max_age" yaml:"max_age"`
	MaxBackups int    `json:"max_backups" yaml:"max_backups"`
	Compress   bool   `json:"compress" yaml:"compress"`
	NoPid      bool   `json:"nopid" yaml:"nopid"`
}

type Server struct {
	Addr               string                     `json:"addr" yaml:"addr"`
	ReadTimeout        time.Duration              `json:"read_timeout" yaml:"read_timeout"`
	WriteTimeout       time.Duration              `json:"write_timeout" yaml:"write_timeout"`
	IdleTimeout        time.Duration              `json:"idle_timeout" yaml:"idle_timeout"`
	ReadHeaderTimeout  time.Duration              `json:"read_header_timeout" yaml:"read_header_timeout"`
	MaxHeaderBytes     int                        `json:"max_header_bytes" yaml:"max_header_bytes"`
	Middleware         []*middlewarev1.Middleware `json:"middleware" yaml:"middleware"`
	PProf              *ServerPProf               `json:"pprof" yaml:"pprof"`
	AccessLog          *ServerAccessLog           `json:"access_log" yaml:"access_log"`
	LocalApiAllowHosts []string                   `json:"local_api_allow_hosts" yaml:"local_api_allow_hosts"`
}

type ServerPProf struct {
	AllowLocalRequest bool   `json:"allow_local_request" yaml:"allow_local_request"`
	Username          string `json:"username" yaml:"username"`
	Password          string `json:"password" yaml:"password"`
}

type ServerAccessLog struct {
	Enabled bool   `json:"enabled" yaml:"enabled"`
	Path    string `json:"path" yaml:"path"`
	Encrypt struct {
		Enabled bool   `json:"enabled" yaml:"enabled"`
		Secret  string `json:"secret" yaml:"secret"`
	} `json:"encrypt" yaml:"encrypt"`
}

type Upstream struct {
	Balancing           string         `json:"balancing" yaml:"balancing"`
	Address             []string       `json:"address" yaml:"address"`
	MaxIdleConns        int            `json:"max_idle_conns" yaml:"max_idle_conns"`
	MaxIdleConnsPerHost int            `json:"max_idle_conns_per_host" yaml:"max_idle_conns_per_host"`
	MaxConnsPerServer   int            `json:"max_conns_per_server" yaml:"max_conns_per_server"`
	InsecureSkipVerify  bool           `json:"insecure_skip_verify" yaml:"insecure_skip_verify"`
	ResolveAddresses    bool           `json:"resolve_addresses" yaml:"resolve_addresses"`
	Features            map[string]any `json:"features" yaml:"features"`
}

type Storage struct {
	Driver          string     `json:"driver" yaml:"driver"`
	DBType          string     `json:"db_type" yaml:"db_type"`
	DBPath          string     `json:"db_path" yaml:"db_path"` // default db path
	AsyncLoad       bool       `json:"async_load" yaml:"async_load"`
	EvictionPolicy  string     `json:"eviction_policy" yaml:"eviction_policy"`
	SelectionPolicy string     `json:"selection_policy" yaml:"selection_policy"`
	SliceSize       uint64     `json:"slice_size" yaml:"slice_size"`
	DirAware        *DirAware  `json:"diraware" yaml:"diraware"`
	Migration       *Migration `json:"migration" yaml:"migration"`
	Buckets         []*Bucket  `json:"buckets" yaml:"buckets"`
}

func (r *Storage) FillDefault() {
	if r.DirAware == nil {
		r.DirAware = &DirAware{
			Enabled:   true,
			StorePath: "/tmp/.diraware",
			AutoClear: true,
		}
	}
}

type Bucket struct {
	Path           string         `json:"path" yaml:"path"`                         // local path or ?
	Driver         string         `json:"driver" yaml:"driver"`                     // native, custom-driver
	Type           string         `json:"type" yaml:"type"`                         // normal, cold, hot, fastmemory
	Weight         int            `json:"weight" yaml:"weight"`                     // relative weight within the same tier
	DBType         string         `json:"db_type" yaml:"db_type"`                   // boltdb, badgerdb, pebble
	DBPath         string         `json:"db_path" yaml:"db_path"`                   // db path, defult: <bucket_path>/.indexdb
	AsyncLoad      bool           `json:"async_load" yaml:"async_load"`             // load metadata async
	SliceSize      uint64         `json:"slice_size" yaml:"slice_size"`             // slice size for each part
	MaxObjectLimit int            `json:"max_object_limit" yaml:"max_object_limit"` // max object limit, upper Bound discard
	MaxSizeBytes   uint64         `json:"max_size_bytes" yaml:"max_size_bytes"`     // memory bucket chunk budget
	DBConfig       map[string]any `json:"db_config" yaml:"db_config"`               // custom db config
}

type DirAware struct {
	Enabled   bool   `json:"enabled" yaml:"enabled"`       // 目录推送标记删除功能开关
	StorePath string `json:"store_path" yaml:"store_path"` // 推送任务储存路径(建议SSD)
	AutoClear bool   `json:"auto_clear" yaml:"auto_clear"` // 自动清理过期任务(凌晨2点左右执行)
}

type (
	Promote struct {
		MinHits        int            `json:"min_hits" yaml:"min_hits"`               // 时间窗口内命中 >= N
		Window         time.Duration  `json:"window" yaml:"window"`                   // 时间窗口 10m
		Cooldown       *time.Duration `json:"cooldown" yaml:"cooldown"`               // 降温后暂停升温的时长，默认取 window，0 表示关闭
		MaxConcurrency int            `json:"max_concurrency" yaml:"max_concurrency"` // 全局自动升温并发上限
	}
	Admission struct {
		Mode            string        `json:"mode" yaml:"mode"`
		MinHits         int           `json:"min_hits" yaml:"min_hits"`
		Window          time.Duration `json:"window" yaml:"window"`
		MinRemainingTTL time.Duration `json:"min_remaining_ttl" yaml:"min_remaining_ttl"`
	}
	Demote struct {
		PerDiskBytesPerSecond int           `json:"per_disk_bytes_per_second" yaml:"per_disk_bytes_per_second"`
		MinHits               int           `json:"min_hits" yaml:"min_hits"`   // 时间窗口内命中 <= N
		Window                time.Duration `json:"window" yaml:"window"`       // 时间窗口 10m
		Occupancy             float64       `json:"occupancy" yaml:"occupancy"` // 热盘存储占用率 >= N%
	}
	WriteBack struct {
		MaxConcurrency        int    `json:"max_concurrency" yaml:"max_concurrency"`
		MaxBytesPerSecond     int    `json:"max_bytes_per_second" yaml:"max_bytes_per_second"`
		PerDiskBytesPerSecond int    `json:"per_disk_bytes_per_second" yaml:"per_disk_bytes_per_second"`
		PerDiskQueueItems     int    `json:"per_disk_queue_items" yaml:"per_disk_queue_items"`
		PerDiskQueueBytes     uint64 `json:"per_disk_queue_bytes" yaml:"per_disk_queue_bytes"`
	}
	Migration struct {
		WriteBack WriteBack `json:"writeback" yaml:"writeback"`
		Mode      string    `json:"mode" yaml:"mode"`
		Admission Admission `json:"admission" yaml:"admission"`
		Enabled   bool      `json:"enabled" yaml:"enabled"`
		Promote   Promote   `json:"promote" yaml:"promote"` // 升温
		Demote    Demote    `json:"demote" yaml:"demote"`   // 降温
	}
)

// PromotionCooldown distinguishes an omitted duration from an explicit 0s.
func (p Promote) PromotionCooldown() time.Duration {
	if p.Cooldown != nil {
		return max(0, *p.Cooldown)
	}
	if p.Window > 0 {
		return p.Window
	}
	return time.Minute
}

type Plugin struct {
	Name    string         `json:"name" yaml:"name"`
	Options map[string]any `json:"options" yaml:"options"`
}

func (r *Plugin) PluginName() string {
	return r.Name
}

func (r *Plugin) Unmarshal(v any) error {
	return mapstruct.Decode(r.Options, v)
}
