UPDATE certificates SET certificate_hash = encode(sha256(convert_to(certificate_data, 'UTF8')), 'hex');
