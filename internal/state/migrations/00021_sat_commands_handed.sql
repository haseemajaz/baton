-- +goose Up
-- Server role: when the poll first handed a command to its Mac (Unix seconds,
-- NULL = not yet). A placement command that was never handed over expires
-- after ten minutes; one that was is running on the Mac and may take as long
-- as a home move does.
ALTER TABLE sat_commands ADD COLUMN handed INT;

-- +goose Down
ALTER TABLE sat_commands DROP COLUMN handed;
