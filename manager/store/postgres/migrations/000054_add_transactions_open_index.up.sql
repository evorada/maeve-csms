-- The transactions that have not ended, in the order in which ListOpenTransactions pages
-- over them: by charge station and id, by their bytes. Only the open transactions are in
-- the index, so it stays small however many transactions have ended.
CREATE INDEX IF NOT EXISTS idx_transactions_open
    ON transactions (charge_station_id COLLATE "C", id COLLATE "C")
    WHERE stop_timestamp IS NULL;
