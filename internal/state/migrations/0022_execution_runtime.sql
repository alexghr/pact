-- NULL means the execution predates runtime tracking; an empty engine ID
-- means Pact has not crossed the boundary where it may start the container.
ALTER TABLE executions ADD COLUMN docker_engine TEXT;
ALTER TABLE executions ADD COLUMN agent_container TEXT NOT NULL DEFAULT '';
