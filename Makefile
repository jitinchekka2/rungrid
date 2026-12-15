SEED ?= 42

.PHONY: up down demo day big abuse test samples clean

up:            ## start one Postgres per region (East :5433, West :5434)
	docker compose up -d --wait

down:
	docker compose down -v

demo: up       ## ONE COMMAND: both regions + UI + a simulated day with failures -> http://localhost:8080
	go run ./cmd/rungrid demo --seed $(SEED)

day: up        ## the day at scale 1, failures injected, audit printed
	go run ./cmd/rungrid day --seed $(SEED) --statement Enterprise-001,Team-001,Free-001

big: up        ## the large day: x100 (6,800 slots, 5,600 tenants, ~900,000 runs), failures injected
	go build -o bin/rungrid ./cmd/rungrid
	/usr/bin/time -l ./bin/rungrid day --seed $(SEED) --scale 100 --explain

abuse: up      ## the three abuse cases, each before and after its fix, same seed
	go run ./cmd/rungrid abuse

test:          ## unit tests (no database needed)
	go vet ./...
	go test ./...

samples: up    ## regenerate everything in docs/samples
	go run ./cmd/rungrid day --seed $(SEED) --statement Enterprise-001,Team-001,Free-001 > docs/samples/day-scale1-seed$(SEED).txt
	go run ./cmd/rungrid abuse
	go build -o bin/rungrid ./cmd/rungrid
	./bin/rungrid day --seed $(SEED) --scale 100 --explain > docs/samples/day-scale100-seed$(SEED).txt

clean:
	rm -rf bin
