package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
)


const (
	iterations     = 10000
	partitionCount = 4 // Количество партиций
	consumerCount  = 4 // Количество консьюмеров
)

func main() {
	ctx := context.Background()

	pgDSN := getEnv("POSTGRES_DSN", "postgres://user:password@localhost:5432/bench?sslmode=disable")
	redisAddr := getEnv("REDIS_ADDR", "localhost:6379")

	db, err := sql.Open("postgres", pgDSN)
	if err != nil {
		log.Fatalf("Ошибка создания клиента Postgres: %v", err)
	}
	defer db.Close()

	waitForPostgres(db)

	_, err = db.Exec(`DROP TABLE IF EXISTS bench_kv; CREATE TABLE bench_kv (k TEXT PRIMARY KEY, v TEXT);`)
	if err != nil {
		log.Fatalf("Ошибка создания таблицы: %v", err)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr: redisAddr,
	})
	defer rdb.Close()

	waitForRedis(ctx, rdb)
	rdb.FlushAll(ctx)

	fmt.Printf("Запуск бенчмарка (%d операций)...\n\n", iterations)

	// 1. PostgreSQL Запись
	start := time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		val := fmt.Sprintf("value_%d", i)
		if _, err := db.Exec("INSERT INTO bench_kv (k, v) VALUES ($1, $2)", key, val); err != nil {
			log.Fatal(err)
		}
	}
	pgWriteTime := time.Since(start)

	// 2. PostgreSQL Чтение
	start = time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		var val string
		if err := db.QueryRow("SELECT v FROM bench_kv WHERE k = $1", key).Scan(&val); err != nil {
			log.Fatal(err)
		}
	}
	pgReadTime := time.Since(start)

	// 3. Redis Запись
	start = time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		val := fmt.Sprintf("value_%d", i)
		if err := rdb.Set(ctx, key, val, 0).Err(); err != nil {
			log.Fatal(err)
		}
	}
	redisWriteTime := time.Since(start)

	// 4. Redis Чтение
	start = time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		if _, err := rdb.Get(ctx, key).Result(); err != nil {
			log.Fatal(err)
		}
	}
	redisReadTime := time.Since(start)

	// 5. Redis Streams (партиции + консьюмеры) Запись и Чтение
	streamWriteTime, streamReadTime := benchRedisStreams(ctx, rdb)

	// Вывод
	fmt.Println("Результаты:")
	fmt.Printf("PostgreSQL    Запись: %v (%.0f op/s)\n", pgWriteTime, float64(iterations)/pgWriteTime.Seconds())
	fmt.Printf("Redis KV      Запись: %v (%.0f op/s)\n", redisWriteTime, float64(iterations)/redisWriteTime.Seconds())
	fmt.Printf("Redis Streams Запись: %v (%.0f op/s)\n", streamWriteTime, float64(iterations)/streamWriteTime.Seconds())
	fmt.Printf("-> Redis KV быстрее Postgres на запись в %.1f раз\n\n", float64(pgWriteTime)/float64(redisWriteTime))

	fmt.Printf("PostgreSQL    Чтение: %v (%.0f op/s)\n", pgReadTime, float64(iterations)/pgReadTime.Seconds())
	fmt.Printf("Redis KV      Чтение: %v (%.0f op/s)\n", redisReadTime, float64(iterations)/redisReadTime.Seconds())
	fmt.Printf("Redis Streams Чтение: %v (%.0f op/s) [%d партиций, %d консьюмеров]\n",
		streamReadTime, float64(iterations)/streamReadTime.Seconds(), partitionCount, consumerCount)
	fmt.Printf("-> Redis KV быстрее Postgres на чтение в %.1f раз\n", float64(pgReadTime)/float64(redisReadTime))
}

func benchRedisStreams(ctx context.Context, rdb *redis.Client) (time.Duration, time.Duration) {
	group := "bench-group"
	partitions := make([]string, partitionCount)
	streamsArgs := make([]string, partitionCount*2)

	// Инициализируем партиции и создаем группу консьюмеров для каждой
	for p := 0; p < partitionCount; p++ {
		partitions[p] = fmt.Sprintf("bench:stream:part:%d", p)
		streamsArgs[p] = partitions[p]
		streamsArgs[partitionCount+p] = ">"

		if err := rdb.XGroupCreateMkStream(ctx, partitions[p], group, "0").Err(); err != nil {
			log.Fatalf("Ошибка создания группы: %v", err)
		}
	}

	// Замер записи в партиции
	start := time.Now()
	for i := 0; i < iterations; i++ {
		part := partitions[i%partitionCount]
		err := rdb.XAdd(ctx, &redis.XAddArgs{
			Stream: part,
			Values: map[string]interface{}{
				"k": fmt.Sprintf("key_%d", i),
				"v": fmt.Sprintf("value_%d", i),
			},
		}).Err()
		if err != nil {
			log.Fatal(err)
		}
	}
	writeDuration := time.Since(start)

	// Замер параллельного чтения консьюмерами
	var processed atomic.Int64
	var wg sync.WaitGroup

	start = time.Now()
	for c := 0; c < consumerCount; c++ {
		wg.Add(1)
		consumerName := fmt.Sprintf("worker-%d", c)

		go func(name string) {
			defer wg.Done()
			for processed.Load() < iterations {
				streams, err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
					Group:    group,
					Consumer: name,
					Streams:  streamsArgs,
					Count:    50,
					Block:    50 * time.Millisecond,
				}).Result()

				if err == redis.Nil {
					continue
				}
				if err != nil {
					log.Printf("Ошибка чтения [%s]: %v", name, err)
					continue
				}

				for _, s := range streams {
					if len(s.Messages) == 0 {
						continue
					}
					ids := make([]string, len(s.Messages))
					for i, msg := range s.Messages {
						ids[i] = msg.ID
					}
					if err := rdb.XAck(ctx, s.Stream, group, ids...).Err(); err != nil {
						log.Fatal(err)
					}
					processed.Add(int64(len(s.Messages)))
				}
			}
		}(consumerName)
	}

	wg.Wait()
	readDuration := time.Since(start)

	return writeDuration, readDuration
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

func waitForPostgres(db *sql.DB) {
	for i := 0; i < 15; i++ {
		if err := db.Ping(); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	log.Fatal("PostgreSQL не ответил вовремя")
}

func waitForRedis(ctx context.Context, rdb *redis.Client) {
	for i := 0; i < 15; i++ {
		if err := rdb.Ping(ctx).Err(); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	log.Fatal("Redis не ответил вовремя")
}