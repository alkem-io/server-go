INSERT INTO profile(entity_id,display_name,tagline,description,location,updated_at)
SELECT "Owner","Title","Tagline","Description",
 CASE WHEN "Location" IS NOT NULL THEN ("Location"-'geoLocation') ||
  CASE WHEN "Location"#>'{geoLocation,isValid}'='true'::jsonb THEN
   jsonb_build_object('lat',"Location"#>'{geoLocation,latitude}','lng',"Location"#>'{geoLocation,longitude}')
  ELSE '{}'::jsonb END
 END,"UpdatedAt"
FROM jsonb_to_recordset($1::jsonb->'Profiles') p("Owner" uuid,"Title" text,"Tagline" text,"Description" text,"Location" jsonb,"UpdatedAt" timestamptz);
