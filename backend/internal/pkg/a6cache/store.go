// Package a6cache stores native scheduling scores and conversation owners in Redis.
package a6cache

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

type Store struct {
	client *redis.Client
}

// New returns nil when the scheduler has no backing Redis client.
func New(client *redis.Client) *Store {
	if client == nil {
		return nil
	}
	return &Store{client: client}
}

// IsMissing recognizes missing keys returned by earlier native response-owner stores.
func IsMissing(err error) bool {
	return errors.Is(err, redis.Nil)
}

func (s *Store) LookupOwner(ctx context.Context, key string) (string, bool, error) {
	owner, err := s.client.Get(ctx, key).Result()
	if IsMissing(err) {
		return "", false, nil
	}
	return owner, err == nil, err
}

type PickRequest struct {
	ScoreKey, SoftKey        string
	Pins, LegacyPins         []string
	AllowedJSON, WeightsJSON string
	Owner, Preferred, Modes  string
	PinTTL, SoftTTL          time.Duration
}

// Resolve all requested bindings and advance smooth weighted round-robin in the same Redis operation.
// A waiting or continuing session never consumes a second first-dispatch turn.
var pickScript = redis.NewScript(`
local allowed=cjson.decode(ARGV[1])
local weights=cjson.decode(ARGV[2])
local owner=ARGV[3]
local modes=ARGV[4]
local ttl=tonumber(ARGV[5])
local pins=string.len(modes)
for i=2,1+pins do
  local value=redis.call('GET',KEYS[i])
  local imported=redis.call('GET',KEYS[i+pins])
  if value and imported and value~=imported then return {'conflict',''} end
  value=value or imported
  if value then
    if owner~='' and owner~=value then return {'conflict',''} end
    owner=value
  elseif string.sub(modes,i-1,i-1)=='r' then return {'unknown',''} end
end
local kind='affinity'
-- Native continuation records are authoritative. A computed session or stock
-- account is only a routing preference and must still be eligible in this plan.
local softKey=KEYS[2+2*pins]
if owner=='' and softKey then
  local candidate=redis.call('GET',softKey)
  if candidate and allowed[candidate] then owner=candidate end
end
if owner=='' and allowed[ARGV[6]] then owner=ARGV[6] end
if owner~='' then
  if not allowed[owner] then return {'unavailable',''} end
else
  kind='new'
  local total=0
  local best=nil
  for _,entry in ipairs(weights) do
    local candidate=entry[1]
    local weight=tonumber(entry[2])
    local score=tonumber(redis.call('HGET',KEYS[1],candidate) or '0')+weight
    total=total+weight
    redis.call('HSET',KEYS[1],candidate,string.format('%.17g',score))
    if best==nil or score>best then owner=candidate; best=score end
  end
  if owner=='' then return {'unavailable',''} end
  redis.call('HSET',KEYS[1],owner,string.format('%.17g',best-total))
  redis.call('EXPIRE',KEYS[1],86400)
end
for i=2,1+pins do
  if string.sub(modes,i-1,i-1)~='p' then redis.call('SET',KEYS[i],owner,'EX',ttl) end
end
if softKey then redis.call('SET',softKey,owner,'EX',ARGV[7]) end
return {kind,owner}
`)

func (s *Store) Pick(ctx context.Context, request PickRequest) (kind, owner string, err error) {
	keys := append([]string{request.ScoreKey}, request.Pins...)
	keys = append(keys, request.LegacyPins...)
	if request.SoftKey != "" {
		keys = append(keys, request.SoftKey)
	}
	reply, err := pickScript.Run(ctx, s.client, keys, request.AllowedJSON, request.WeightsJSON, request.Owner,
		request.Modes, int64(request.PinTTL/time.Second), request.Preferred, int64(request.SoftTTL/time.Second)).StringSlice()
	if err != nil {
		return "", "", err
	}
	if len(reply) != 2 {
		return "", "", errors.New("invalid native scheduler reply")
	}
	return reply[0], reply[1], nil
}

var rememberScript = redis.NewScript(`
for _,key in ipairs(KEYS) do
  local old=redis.call('GET',key)
  if old and old~=ARGV[1] then redis.call('SET',key,'!','EX',ARGV[2])
  else redis.call('SET',key,ARGV[1],'EX',ARGV[2]) end
end
return 1
`)

func (s *Store) RememberOwner(ctx context.Context, keys []string, owner string, ttl time.Duration) error {
	return rememberScript.Run(ctx, s.client, keys, owner, int64(ttl/time.Second)).Err()
}
