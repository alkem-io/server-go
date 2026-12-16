-- A Space's default for new Subspaces may use a Space template from any level.
UPDATE public.template_slot SET level = NULL WHERE slot = 'subspace_default';
