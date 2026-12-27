package redis

// Commands of Redis 8 (with its modules) and Valkey 9, by the flags their
// COMMAND reply gives them; subcommands are written command|subcommand.

// readOnlyCmds have the readonly flag (minus the debugging ones, which
// have side effects).
const readOnlyCmds = `
arcount arget argetrange argrep arinfo arlastitems arlen armget arnext arop arscan bf.card bf.exists bf.info
bf.mexists bf.scandump bitcount bitfield_ro bitpos bitrangeintarray cf.compact cf.count cf.exists cf.info
cf.mexists cf.scandump clusterscan cms.info cms.query dbsize digest dump eval_ro evalsha_ro exists expiretime
fcall_ro ft._list ft.aggregate ft.aliaslist ft.config|get ft.config|help ft.cursor ft.cursor|read ft.dictdump
ft.explain ft.explaincli ft.get ft.hybrid ft.info ft.mget ft.profile ft.search ft.spellcheck ft.sugget
ft.suglen ft.syndump ft.tagvals geodist geohash geopos georadius_ro georadiusbymember_ro geosearch get getbit
getrange hexists hexpiretime hget hgetall hkeys hlen hmget hpexpiretime hpttl hrandfield hscan hstrlen httl
hvals json.arrindex json.arrlen json.get json.mget json.objkeys json.objlen json.resp json.strlen json.type
keys lcs lindex llen lolwut lpos lrange memory|usage mget object|encoding object|freq object|idletime
object|refcount pexpiretime pfcount phget phgetall phmget phpathcount phpathexists phpathscan phprefixes
phscan pttl randomkey scan scard sdiff sdiffcard search.clusterinfo sexpiretime sinter sintercard sismember
smembers smismember sort_ro spexpiretime spttl srandmember sscan strlen sttl substr sunion sunioncard
tdigest.byrank tdigest.byrevrank tdigest.cdf tdigest.info tdigest.max tdigest.min tdigest.quantile
tdigest.rank tdigest.revrank tdigest.trimmed_mean topk.count topk.info topk.list topk.query touch ts.get
ts.info ts.mget ts.mrange ts.mrevrange ts.nrange ts.nrevrange ts.queryindex ts.querylabels ts.range ts.read
ts.revrange ttl type vcard vdim vemb vgetattr vinfo vismember vlinks vrandmember vrange vsim xinfo|consumers
xinfo|groups xinfo|stream xlen xpending xrange xread xrevrange zcard zcount zdiff zinter zintercard zlexcount
zmscore zrandmember zrange zrangebylex zrangebyscore zrank zrevrange zrevrangebylex zrevrangebyscore zrevrank
zscan zscore zunion`

// writeCmds have the write flag.
const writeCmds = `
append ardel ardelrange arinsert armset arring arseek arset bf.add bf.insert bf.loadchunk bf.madd bf.reserve
bitfield bitop bless|clear bless|set blmove blmovem blmpop blpop brpop brpoplpush bzmove bzmpop bzpopmax
bzpopmin cf.add cf.addnx cf.del cf.insert cf.insertnx cf.loadchunk cf.reserve cluster|flushslot cms.incrby
cms.initbydim cms.initbyprob cms.merge copy decr decrby del delex delifeq expire expireat flushall flushdb
ft._aliasaddifnx ft._aliasdelifx ft._alterifnx ft._createifnx ft._dropifx ft._dropindexifx ft.add ft.aliasadd
ft.aliasdel ft.aliasupdate ft.alter ft.config|set ft.create ft.del ft.dictadd ft.dictdel ft.drop ft.dropindex
ft.safeadd ft.sugadd ft.sugdel ft.synadd ft.synupdate function|delete function|flush function|load
function|restore geoadd georadius georadiusbymember geosearchstore getdel getex getset hdel hexpire hexpireat
hgetdel hgetex himport|set hincrby hincrbyfloat hmset hpersist hpexpire hpexpireat hset hsetex hsetnx incr
incrby incrbyfloat increx json.arrappend json.arrinsert json.arrpop json.arrtrim json.clear json.del
json.forget json.merge json.mset json.numincrby json.nummultby json.numpowby json.set json.strappend
json.toggle linsert lmove lmovem lmpop lpop lpush lpushx lrem lset ltrim migrate move mset msetex msetnx
persist pexpire pexpireat pfadd pfdebug pfmerge phdel phmset phpathdel phset psetex rename renamenx restore
restore-asking rpop rpoplpush rpush rpushx sadd saddex sdiffstore set setbit setex setnx setrange sexpire
sexpireat sinterstore smove sort spersist spexpire spexpireat spop srem sunionstore swapdb tdigest.add
tdigest.create tdigest.merge tdigest.reset topk.add topk.incrby topk.reserve trimslots ts.add ts.alter
ts.create ts.createrule ts.decrby ts.del ts.deleterule ts.incrby ts.madd unlink vadd vrem vsetattr xack
xackdel xadd xautoclaim xcfgset xclaim xdel xdelex xgroup|create xgroup|createconsumer xgroup|delconsumer
xgroup|destroy xgroup|setid xidmprecord xnack xreadgroup xsetid xtrim zadd zdiffstore zincrby zinterstore
zmove zmovemember zmpop zpopmax zpopmin zrangestore zrem zremrangebylex zremrangebyrank zremrangebyscore
zunionstore`

// otherCmds have neither: classes.go says what they are.
const otherCmds = `
acl acl|cat acl|delrole acl|deluser acl|digest acl|dryrun acl|genpass acl|getrole acl|getuser acl|help
acl|list acl|load acl|log acl|roles acl|save acl|setrole acl|setuser acl|users acl|whoami asking auth backup
backup|abort backup|cleanup backup|help backup|list backup|seal backup|start backup|status bgrewriteaof bgsave
bless bless|get bless|scan client client|caching client|capa client|getname client|getredir client|help
client|id client|import-source client|info client|kill client|list client|no-evict client|no-touch
client|pause client|reply client|setinfo client|setname client|tracking client|trackinginfo client|unblock
client|unpause cluster cluster|addslots cluster|addslotsrange cluster|bumpepoch cluster|cancelslotmigrations
cluster|count-failure-reports cluster|countkeysinslot cluster|delslots cluster|delslotsrange cluster|failover
cluster|flushslots cluster|forget cluster|getkeysinslot cluster|getslotmigrations cluster|help cluster|info
cluster|keyslot cluster|links cluster|meet cluster|migrateslots cluster|migration cluster|myid
cluster|myshardid cluster|nodes cluster|replicas cluster|replicate cluster|reset cluster|saveconfig
cluster|set-config-epoch cluster|setslot cluster|shards cluster|slaves cluster|slot-stats cluster|slots
cluster|syncslots command commandlog commandlog|get commandlog|help commandlog|len commandlog|reset
command|count command|docs command|getkeys command|getkeysandflags command|help command|info command|list
config config|get config|help config|info config|resetstat config|rewrite config|set debug discard echo eval
evalsha exec failover fcall function function|dump function|help function|kill function|list function|stats
hello himport himport|discard himport|discardall himport|prepare hotkeys hotkeys|get hotkeys|help
hotkeys|reset hotkeys|start hotkeys|stop info lastsave latency latency|doctor latency|graph latency|help
latency|histogram latency|history latency|latest latency|reset memory memory|doctor memory|help
memory|malloc-stats memory|purge memory|stats module module|help module|list module|load module|loadex
module|unload monitor multi object object|help pfselftest ping psubscribe psync publish pubsub pubsub|channels
pubsub|help pubsub|numpat pubsub|numsub pubsub|shardchannels pubsub|shardnumsub punsubscribe quit readonly
readwrite replconf replicaof reset role save script script|debug script|exists script|flush script|help
script|kill script|load script|show select shutdown slaveof slowlog slowlog|get slowlog|help slowlog|len
slowlog|reset spublish ssubscribe subscribe sunsubscribe sync time unsubscribe unwatch wait waitaof watch
xgroup xgroup|help xinfo xinfo|help`
