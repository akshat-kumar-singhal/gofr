CREATE TABLE healthy_orders (id INT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE empty_orders (id INT PRIMARY KEY, name TEXT NOT NULL);

INSERT INTO healthy_orders (id, name) SELECT i, 'order-' || i FROM generate_series(1, 2000) AS i;

-- Row 1500 divides by zero, after the rows before it were read.
CREATE VIEW broken_orders AS
SELECT id, CASE WHEN id = 1500 THEN (1 / (id - id))::text ELSE name END AS name FROM healthy_orders;
