SET SESSION cte_max_recursion_depth = 5000;

CREATE TABLE healthy_orders (id INT PRIMARY KEY, name VARCHAR(50) NOT NULL);
CREATE TABLE empty_orders (id INT PRIMARY KEY, name VARCHAR(50) NOT NULL);

INSERT INTO healthy_orders (id, name)
WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 2000)
SELECT i, CONCAT('order-', i) FROM n;

DELIMITER //
CREATE FUNCTION fail_at_1500(id INT, name VARCHAR(50)) RETURNS VARCHAR(50) DETERMINISTIC NO SQL
BEGIN
  IF id = 1500 THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'boom at row 1500';
  END IF;
  RETURN name;
END//
DELIMITER ;

CREATE VIEW broken_orders AS SELECT id, fail_at_1500(id, name) AS name FROM healthy_orders;
