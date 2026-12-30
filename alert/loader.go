package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"goalert-engine/config"
	"io/ioutil"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"goalert-engine/realtime"

	"github.com/dgraph-io/ristretto"
	"github.com/supabase-community/supabase-go"
	"go.uber.org/zap"
)

type SupabaseRuleLoader struct {
	client            *supabase.Client
	production        *supabase.Client // machine address tables
	cache             *ristretto.Cache
	ttl               time.Duration
	TableName         string
	logger            *zap.Logger
	realtime          *realtime.Client
	projectRef        string
	schema            string
	ForeignKey        string
	ForeignKeyCheck   string
	RealtimeTableName string

	formatsMu sync.Mutex
	formats   map[string]map[string]FieldFormat // last good read, by device_id
}

func NewSupabaseRuleLoader(cfg config.Config, logger *zap.Logger) (*SupabaseRuleLoader, error) {
	u, err := url.Parse(cfg.Supabase.URL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Supabase URL: %w", err)
	}
	projectRef := strings.TrimSuffix(strings.TrimPrefix(u.Hostname(), "db."), ".supabase.co")

	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: 1e7,
		MaxCost:     100,
		BufferItems: 64,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize cache: %w", err)
	}

	client, err := supabase.NewClient(cfg.Supabase.URL, cfg.Supabase.Key, &supabase.ClientOptions{
		Schema: cfg.Supabase.Schema,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Supabase client: %w", err)
	}

	production, err := supabase.NewClient(cfg.Supabase.URL, cfg.Supabase.Key, &supabase.ClientOptions{
		Schema: "production",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Supabase client: %w", err)
	}

	rtClient := realtime.CreateRealtimeClient(projectRef, cfg.Supabase.Key, logger)
	if err := rtClient.Connect(); err != nil {
		return nil, fmt.Errorf("failed to connect to realtime service: %w", err)
	}

	return &SupabaseRuleLoader{
		client:            client,
		production:        production,
		cache:             cache,
		ttl:               5 * time.Minute,
		logger:            logger,
		realtime:          rtClient,
		projectRef:        projectRef,
		schema:            cfg.Supabase.Schema,
		TableName:         cfg.Supabase.Table,
		RealtimeTableName: cfg.Supabase.Realtime,
		ForeignKey:        cfg.Supabase.ForeignKey,
		ForeignKeyCheck:   cfg.Supabase.ForeignKeyCheck,
	}, nil
}

// rulesBroadcastTopic is sent by app.broadcast_table_change (supabase repo)
// for every change of alerts.alert_rules, alerts.model_group and
// alerts.model_group_rules. Only roles that bypass RLS (service_role) can
// join it.
const rulesBroadcastTopic = "service:alert-rules"

// rulesSafetyReload re-reads the rules periodically while listening on
// Broadcast, which (unlike the WAL) has no replay: a change sent while the
// socket was reconnecting would otherwise be missed until the next one.
const rulesSafetyReload = 10 * time.Minute

// WatchChanges reloads all rules whenever anything that affects the active
// rule set changes.
//
// Preferred: the private Broadcast topic service:alert-rules (no
// postgres_changes subscription, so this service no longer keeps the
// Realtime WAL poller running). Fallback, when that topic can't be joined
// (older database without the broadcast trigger, a non-service key, or a
// schema other than "alerts"): postgres_changes on the three tables, which
// must then be in the supabase_realtime publication.
func (s *SupabaseRuleLoader) WatchChanges(ctx context.Context, onUpdate func([]AlertRule)) error {
	reload := func(source string) {
		s.cache.Del("all_rules")
		updatedRules, err := s.GetRules()
		if err != nil {
			s.logger.Error("Failed to reload rules", zap.String("source", source), zap.Error(err))
			return
		}
		onUpdate(updatedRules)
	}

	if s.schema == "alerts" {
		err := s.realtime.ListenToBroadcast(realtime.BroadcastOptions{
			Topic:   rulesBroadcastTopic,
			Private: true,
		}, func(event string, payload map[string]any) {
			table, _ := payload["table"].(string)
			s.logger.Info("Rules source changed — reloading",
				zap.String("table", table),
				zap.String("operation", event),
				zap.String("via", "broadcast"),
			)
			reload(table)
		})
		if err == nil {
			s.logger.Info("Watching rule changes via Broadcast", zap.String("topic", rulesBroadcastTopic))
			go func() {
				ticker := time.NewTicker(rulesSafetyReload)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						s.logger.Info("Stopping realtime watcher")
						return
					case <-ticker.C:
						reload("periodic")
					}
				}
			}()
			return nil
		}
		s.logger.Warn("Broadcast topic unavailable, falling back to postgres_changes",
			zap.String("topic", rulesBroadcastTopic), zap.Error(err))
	}

	watched := []struct {
		table  string
		reason string
	}{
		{"alert_rules", "rule created/updated/deleted"},
		{"model_group", "group enabled toggle / group deleted"},
		{"model_group_rules", "rule added to / removed from a group"},
	}

	for _, w := range watched {
		table, reason := w.table, w.reason
		err := s.realtime.ListenToPostgresChanges(realtime.PostgresChangesOptions{
			Schema: s.schema,
			Table:  table,
			Filter: "",
		}, func(payload map[string]any) {
			s.logger.Info("Rules source changed — reloading",
				zap.String("table", table),
				zap.String("reason", reason),
			)
			reload(table)
		})
		if err != nil {
			return fmt.Errorf("failed to watch %s: %w", table, err)
		}
	}

	go func() {
		<-ctx.Done()
		s.logger.Info("Stopping realtime watcher")
	}()

	return nil
}

func (s *SupabaseRuleLoader) GetRules() ([]AlertRule, error) {
	if val, ok := s.cache.Get("all_rules"); ok {
		if rules, ok := val.([]AlertRule); ok {
			s.logger.Info("Rules loaded from cache", zap.Int("count", len(rules)))
			return rules, nil
		}
		return nil, errors.New("invalid cache type")
	}

	rules, err := s.loadFromSupabase()
	if err != nil {
		return nil, fmt.Errorf("failed to load rules: %w", err)
	}

	s.logger.Info("Rules loaded from Supabase", zap.Int("count", len(rules)))
	s.cache.SetWithTTL("all_rules", rules, 1, s.ttl)
	return rules, nil
}

// loadFieldFormats reads the name, unit and decimals each machine sets for its
// fields. They are only for the alert text, so a failed read keeps the last
// good ones and never stops the rules from loading.
func (s *SupabaseRuleLoader) loadFieldFormats() map[string]map[string]FieldFormat {
	s.formatsMu.Lock()
	defer s.formatsMu.Unlock()

	var rows []machineRow
	_, err := s.production.
		From("machine_with_devices").
		Select("devices,field_labels:config->field_labels", "", false).
		ExecuteTo(&rows)
	if err != nil {
		s.logger.Warn("Could not read machine field settings — alert text may show raw values", zap.Error(err))
		return s.formats
	}
	s.formats = fieldFormats(rows)
	return s.formats
}

func (s *SupabaseRuleLoader) loadFromSupabase() ([]AlertRule, error) {
	// Only load rules that belong to an ENABLED model group.
	// Join: alert_rules → model_group_rules → model_group (enabled = true)
	var dbRules []struct {
		ID         string           `json:"id"`
		TenantID   string           `json:"tenant_id"`
		DeviceID   string           `json:"device_id"`
		Topics     []string         `json:"topics"`
		Table      string           `json:"table"`
		Field      string           `json:"field"`
		Category   string           `json:"category"`
		Device     string           `json:"device"`
		Conditions []AlertCondition `json:"conditions"`
	}

	_, err := s.client.
		From(s.TableName).
		Select("*, model_group_rules!inner(*), model_group!inner(*)", "", false).
		Eq("model_group.enabled", "true").
		ExecuteTo(&dbRules)
	if err != nil {
		s.logger.Error("Supabase query failed",
			zap.String("table", s.TableName),
			zap.String("schema", s.schema),
			zap.Error(err),
		)
		return nil, fmt.Errorf("supabase query failed: %w", err)
	}

	s.logger.Info("Fetched rules from DB", zap.Int("count", len(dbRules)))

	formats := s.loadFieldFormats()

	rules := make([]AlertRule, len(dbRules))
	for i, r := range dbRules {
		rules[i] = *NewAlertRule(
			r.ID,
			r.TenantID,
			r.DeviceID,
			r.Topics,
			r.Table,
			r.Field,
			r.Category,
			r.Device,
			r.Conditions,
			s.logger,
		)
		rules[i].formats = formats[r.DeviceID]
	}

	return rules, nil
}

func (s *SupabaseRuleLoader) Close() error {
	if s.realtime != nil {
		return s.realtime.Disconnect()
	}
	return nil
}

func LoadRulesFromFile(path string, logger *zap.Logger) []AlertRule {
	data, err := ioutil.ReadFile(path)
	if err != nil {
		log.Fatalf("Failed to read rules file: %v", err)
	}

	var fileRules []struct {
		ID         string           `json:"id"`
		TenantID   string           `json:"tenant_id"`
		DeviceID   string           `json:"device_id"`
		Topics     []string         `json:"topics"`
		Table      string           `json:"table"`
		Field      string           `json:"field"`
		Category   string           `json:"category"`
		Device     string           `json:"device"`
		Conditions []AlertCondition `json:"conditions"`
	}

	if err := json.Unmarshal(data, &fileRules); err != nil {
		log.Fatalf("Failed to unmarshal rules: %v", err)
	}

	rules := make([]AlertRule, len(fileRules))
	for i, r := range fileRules {
		rules[i] = *NewAlertRule(r.ID, r.TenantID, r.DeviceID, r.Topics, r.Table, r.Field, r.Category, r.Device, r.Conditions, logger)
	}
	return rules
}
