SELECT sum(i) AS reference_series_sum
FROM generate_series(1, :reference_size::integer) AS series(i);
