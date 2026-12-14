package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"time"

 _ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"

)



const iterations = 10000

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

	start := time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		val := fmt.Sprintf("value_%d", i)
		if _, err := db.Exec("INSERT INTO bench_kv (k, v) VALUES ($1, $2)", key, val); err != nil {
			log.Fatal(err)
		}
	}
	pgWriteTime := time.Since(start)

	start = time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		var val string
		if err := db.QueryRow("SELECT v FROM bench_kv WHERE k = $1", key).Scan(&val); err != nil {
			log.Fatal(err)
		}
	}
	pgReadTime := time.Since(start)

	start = time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		val := fmt.Sprintf("value_%d", i)
		if err := rdb.Set(ctx, key, val, 0).Err(); err != nil {
			log.Fatal(err)
		}
	}
	redisWriteTime := time.Since(start)

	start = time.Now()
	for i := 0; i < iterations; i++ {
		key := fmt.Sprintf("key_%d", i)
		if _, err := rdb.Get(ctx, key).Result(); err != nil {
			log.Fatal(err)
		}
	}
	redisReadTime := time.Since(start)

	fmt.Println("Результаты (меньше = быстрее):")
	fmt.Printf("PostgreSQL Запись: %v (%.0f op/s)\n", pgWriteTime, float64(iterations)/pgWriteTime.Seconds())
	fmt.Printf("Redis      Запись: %v (%.0f op/s)\n", redisWriteTime, float64(iterations)/redisWriteTime.Seconds())
	fmt.Printf("-> Redis быстрее на запись в %.1f раз\n\n", float64(pgWriteTime)/float64(redisWriteTime))

	fmt.Printf("PostgreSQL Чтение: %v (%.0f op/s)\n", pgReadTime, float64(iterations)/pgReadTime.Seconds())
	fmt.Printf("Redis      Чтение: %v (%.0f op/s)\n", redisReadTime, float64(iterations)/redisReadTime.Seconds())
	fmt.Printf("-> Redis быстрее на чтение в %.1f раз\n", float64(pgReadTime)/float64(redisReadTime))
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